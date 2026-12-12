-- | Arrays (spec/design/array.md, array-functions.md): the ARRAY[…] constructor, subscripts and
-- slices, quantified ANY/ALL comparisons, the `||` / `@>` / `<@` / `&&` operators and the array
-- function surface. Every constructor/access/call node rides one operator_eval; ANY/ALL also
-- charge one per element compared, following the IN list it generalizes (array-functions.md §11.4).
module Jed.Arrays
  ( arrayCtor
  , arrayAccess
  , growthCharge
  , quantFold
  , quantArray
  , arrayBinary
  , arrayBinaryOn
  , arrayCall
  , elementsOf
  , unnestRows
  , concatArrays
  , isNullLiteral
  , containerOperands
  ) where

import Control.Exception (catch, throwIO)
import Control.Monad (forM, unless, when)
import Data.IORef
import qualified Data.Map.Strict as M
import Data.List (intercalate)
import Data.Maybe (isNothing, fromMaybe, isJust)
import Jed.Ast
import Jed.AstUtil (isAdaptable, literalOf, unwrap)
import Jed.Casts
import Jed.Compare (compareValues)
import Jed.Error
import Jed.Expr
import Jed.Gen.Costs
import Jed.Host (implicitCastReaches)
import Jed.Meter
import Jed.Render (renderValue)
import Jed.Resolve
import Jed.Utf8 (utf8Length)
import Jed.Payload (payload, valueBytes)
import Jed.Types
import Jed.Value
import Jed.Zone (utcZone)

-- | A flattened row-major element list.
elementsOf :: Value -> [Value]
elementsOf v = if isNull v then [] else arrElems (arrOf v)

isNullLiteral :: Expr -> Bool
isNullLiteral e = case e of
  Lit LWord "null" -> True
  _ -> False

-- | ARRAY[e1, …] (nested brackets build a multidimensional value) or ARRAY(subquery).
arrayCtor :: Resolver -> [Expr] -> Maybe SqlType -> IO Expression
arrayCtor r elems ctx = do
  let elemHint = ctx >>= \t -> if tKind t == KArray then tElement t else Nothing
      nested = not (null elems) && all isCtor elems
      isCtor e = case e of
        ArrayCtor _ Nothing -> True
        _ -> False
  if nested
    then do
      subs <- forM elems $ \e -> case e of
        ArrayCtor es Nothing -> arrayCtor r es ctx
        _ -> throwIO (sqlError "XX000" "internal: nested array")
      t <- foldl (\acc s -> acc >>= \x -> either throwIO pure (common x (exType s))) (pure (exType (head subs))) (tail subs)
      pure (stackArrays t subs)
    else do
      when (null elems && maybe True (const False) elemHint) $ throwIO (sqlError "42P18" "cannot determine type of empty array")
      parts0 <- forM elems $ \e -> resolve r e (if isNullLiteral e then Nothing else elemHint)
      let isStrLit e = case e of
            Lit LString _ -> True
            _ -> False
          arrayTyped = [exType p | (e, p) <- zip elems parts0, not (isStrLit e), tKind (exType p) == KArray]
          scalarTyped = [() | (e, p) <- zip elems parts0, not (isStrLit e), not (isNullLiteral e), tKind (exType p) `notElem` [KArray, KUnknown]]
      -- array-valued elements beside non-array ones do not unify (array.md §11: 42804)
      when (not (null arrayTyped) && not (null scalarTyped)) $ throwIO (typeMismatch "ARRAY types cannot be matched")
      -- a bare string literal takes the type the other elements choose (types.md §5)
      let others = [exType p | (e, p) <- zip elems parts0, not (isStrLit e), not (isNullLiteral e), tKind (exType p) /= KUnknown]
          hint = case others of
            (x : xs) | elemHint == Nothing -> either (const Nothing) Just (foldl (\acc y -> acc >>= \a -> common a y) (Right x) xs)
            _ -> Nothing
      parts <- case hint of
        Just h | literalAdapts h -> forM (zip elems parts0) $ \(e, p) -> if isStrLit e then resolve r e (Just h) else pure p
        _ -> pure parts0
      let typed = [exType p | (e, p) <- zip elems parts, not (isNullLiteral e), tKind (exType p) /= KUnknown]
      -- explicitly typed elements keep their type; the hint applies when none is typed
      et <- case (elemHint, typed) of
        (Just h, []) -> pure h
        (Just h, x : xs) | all (\p -> not (isExplicit p)) elems -> foldl (\acc y -> acc >>= \a -> either throwIO pure (common a y)) (pure h) (x : xs)
        (Just _, x : xs) -> foldl (\acc y -> acc >>= \a -> either throwIO pure (common a y)) (pure x) xs
        (Nothing, []) -> pure tText
        (Nothing, x : xs) -> foldl (\acc y -> acc >>= \a -> either throwIO pure (common a y)) (pure x) xs
      if tKind et == KArray
        then pure (stackArrays et parts)
        else do
          -- an f32 element of an f64[] is an ordinary widening cast (cost.md "Mixed-width floats")
          parts <- forM parts $ \p -> if tKind et == KF64 && tKind (exType p) == KF32 then widenFloat r p else pure p
          let t = tArray et
          foldWith r . (\x -> x {exConstant = all exConstant parts, exNode = NAdmitted "array" parts}) . mkExpr t $ \m -> do
            operation m
            vs <- mapM (\p -> exRun p m >>= \v -> castValue Nothing v et) parts
            growthCharge m (all exConstant parts) (vArray t (if null vs then arrayEmpty else arrayVector vs))

-- | Array-valued elements stack into one more dimension (array.md §4): rectangular or 2202E.
stackArrays :: SqlType -> [Expression] -> Expression
stackArrays t subs =
      (\x -> x {exConstant = all exConstant subs}) . mkExpr t $ \m -> do
        operation m
        vs <- mapM (\s -> exRun s m) subs
        let arrs = map arrOf vs
            nonEmpty = [a | (v, a) <- zip vs arrs, not (isNull v), not (null (arrDims a))]
        if null nonEmpty
          then pure (vArray t arrayEmpty)
          else do
            let d0 = arrDims (head nonEmpty)
            unless (length nonEmpty == length vs && all ((== d0) . arrDims) nonEmpty) $
              throwIO (sqlError "2202E" "multidimensional arrays must have array expressions with matching dimensions")
            elemsCast <- mapM (\x -> castValue Nothing x (fromMaybe tUnknown (tElement t))) (concatMap arrElems nonEmpty)
            growthCharge m (all exConstant subs) (vArray t (SqlArr (length vs : d0) (1 : arrLower (head nonEmpty)) elemsCast))

-- | An element written with an explicit type (a cast), which a context hint does not override.
isExplicit :: Expr -> Bool
isExplicit e = case e of
  Cast _ _ -> True
  Stored _ x -> isExplicit x
  _ -> False

-- | A growth kernel's output charge (cost.md §3): `scalar_byte × payload(result)` after
-- construction, guarded, with no reservation; a NULL result or all-constant operands charge nothing.
growthCharge :: Meter -> Bool -> Value -> IO Value
growthCharge m allConst v
  | allConst || isNull v = pure v
  | otherwise = do
      scalarInput m (payload v)
      guard m
      pure v

-- | a[i], a[i][j], a[m:n] (array.md §6).
arrayAccess :: Resolver -> Expr -> [Subscript] -> IO Expression
arrayAccess r base subs = do
  b <- resolve r base Nothing
  unless (tKind (exType b) == KArray) $ throwIO (typeMismatch ("cannot subscript type " ++ typeName (exType b) ++ " because it does not support subscripting"))
  let slice = any subSlice subs
      et = fromMaybe tUnknown (tElement (exType b))
      resultT = if slice then exType b else et
  bounds <- forM subs $ \s -> do
    lo <- mapM (\e -> resolve r e (Just tI32)) (subLo s)
    hi <- mapM (\e -> resolve r e (Just tI32)) (subHi s)
    forM_' (maybe [] pure lo ++ maybe [] pure hi) $ \x -> unless (isInteger (exType x) || tKind (exType x) == KUnknown) $ throwIO (typeMismatch "array subscript must have type integer")
    pure (s, lo, hi)
  pure . mkExpr resultT $ \m -> do
    operation m
    v <- exRun b m
    -- every subscript is evaluated before a NULL one yields NULL; only a NULL array skips them
    -- (array.md §6, functions.md §3)
    specs <-
      if isNull v
        then pure []
        else forM bounds $ \(s, lo, hi) -> do
          l <- mapM (\e -> exRun e m) lo
          h <- mapM (\e -> exRun e m) hi
          pure (subSlice s, l, h)
    if isNull v || any (\(_, l, h) -> maybe False isNull l || maybe False isNull h) specs
      then pure (nullOf resultT)
      else do
        let a = arrOf v
            nd = length (arrDims a)
        if not slice
          then
            if length specs /= nd || nd == 0
              then pure (nullOf resultT)
              else do
                let idx = [fromIntegral (intOf (fromMaybe (vInt64 0) l)) | (_, l, _) <- specs]
                    ok = and [i >= lb && i < lb + d | (i, lb, d) <- zip3 idx (arrLower a) (arrDims a)]
                    offset = foldl (\acc (i, lb, d) -> acc * d + (i - lb)) 0 (zip3 idx (arrLower a) (arrDims a))
                pure (if ok then arrElems a !! offset else nullOf resultT)
          else
            if nd == 0 || length specs > nd
              then pure (vArray resultT arrayEmpty)
              else do
                let ranges =
                      [ if i < length specs
                          then
                            let (isSlice, l, h) = specs !! i
                                lo' = if isSlice then maybe lb (fromIntegral . intOf) l else 1
                                hi' = if isSlice then maybe (lb + d - 1) (fromIntegral . intOf) h else maybe (lb + d - 1) (fromIntegral . intOf) l
                             in (max lo' lb, min hi' (lb + d - 1))
                          else (lb, lb + d - 1)
                      | (i, lb, d) <- zip3 [0 ..] (arrLower a) (arrDims a)
                      ]
                if any (\(x, y) -> x > y) ranges
                  then pure (vArray resultT arrayEmpty)
                  else do
                    let strides = tail (scanr (*) 1 (arrDims a))
                        positions = sequence [[x - lb | x <- [lo' .. hi']] | ((lo', hi'), lb) <- zip ranges (arrLower a)]
                        picked = [arrElems a !! sum (zipWith (*) p strides) | p <- positions]
                        dims' = [y - x + 1 | (x, y) <- ranges]
                    pure (vArray resultT (SqlArr dims' (map (const 1) dims') picked))
  where
    forM_' xs f = mapM_ f xs

-- | The 3VL ANY/ALL fold over elements (IN's membership generalized), one operator_eval each.
quantFold :: Meter -> (Value -> Value -> IO Ordering) -> String -> Bool -> Value -> [Value] -> IO Value
quantFold m cmp op isAll x es = go False es
  where
    test o = case op of
      "=" -> o == EQ
      "<" -> o == LT
      ">" -> o == GT
      "<=" -> o /= GT
      ">=" -> o /= LT
      _ -> o /= EQ
    go unknown [] = pure (if unknown then nullOf tBool else vBool isAll)
    go unknown (e : rest) = do
      operation m
      if isNull x || isNull e
        then go True rest
        else do
          o <- cmp x e
          let t = test o
          if t /= isAll then pure (vBool t) else go unknown rest

-- | x op ANY/ALL(array) (array-functions.md §11).
quantArray :: Resolver -> String -> Expr -> String -> Expr -> IO Expression
quantArray r op lhs quant arrE = do
  when (isNullLiteral arrE) $ throwIO (sqlError "42P18" "could not determine polymorphic type because input has type unknown")
  x0 <- resolve r lhs Nothing
  -- `x op ANY ($N)` types $N as the array of x's type (api.md §5)
  arr0 <- case arrE of
    Param _ | tKind (exType x0) `notElem` [KUnknown, KRecord] -> resolve r arrE (Just (tArray (exType x0)))
    -- A bare ARRAY[...] takes the comparison's element hint for both parameters
    -- and adaptable string literals (array-functions.md §11.3).
    ArrayCtor es Nothing
      | tKind (exType x0) `notElem` [KArray, KUnknown, KRecord]
      , all (\e -> (isParamSyntax e && not (isHost (exType x0))) || isNullLiteral e || (isBareString e && literalAdapts (exType x0))) es
      , any (\e -> isParamSyntax e || isBareString e) es ->
          resolve r arrE (Just (tArray (exType x0)))
    _ -> resolve r arrE Nothing
  arr1 <-
    if tKind (exType arr0) == KArray || tKind (exType x0) == KUnknown
      then pure arr0
      else if tKind (exType arr0) `elem` [KUnknown, KText] && isStringOrParam arrE then resolve r arrE (Just (tArray (exType x0))) else pure arr0
  unless (tKind (exType arr1) == KArray) $ throwIO (sqlError "42809" ("op ANY/ALL (array) requires array on right side"))
  let et0 = fromMaybe tUnknown (tElement (exType arr1))
  x1 <- if tKind (exType x0) == KUnknown || literalSyntax lhs then resolve r lhs (Just et0) else pure x0
  -- a host type beside the element type: the one implicit direction registered (host-types.md §5.2);
  -- the array side converts element-wise
  let reg = hostRegistry r
      xt1 = exType x1
      xy = implicitCastReaches reg xt1 et0
      yx = implicitCastReaches reg et0 xt1
      hostPair = isHost xt1 || isHost et0
      asArray t = let at = tArray t
                   in (mkExpr at (\m -> exRun arr1 m >>= \v -> castUnify m v at)) {exNode = NCall "array_cast" [arr1]}
      reconcile
        | hostPair && xy && not yx = (\x' -> (x', arr1)) <$> coerceArg r x1 et0
        | hostPair && yx && not xy = pure (x1, asArray xt1)
        | isFloat xt1 && isNumeric et0 && not (isFloat et0) = pure (x1, asArray tF64)
        | isFloat et0 && isNumeric xt1 && not (isFloat xt1) = (\x' -> (x', arr1)) <$> coerceArg r x1 tF64
        | otherwise = pure (x1, arr1)
  (x, arr) <- reconcile
  let et = fromMaybe tUnknown (tElement (exType arr))
  case compatible (exType x) et of
    Left _ -> throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " " ++ op ++ " " ++ typeName et))
    Right _ -> pure ()
  -- an ordering quantifier compares under the left operand and the array's collation
  coll <- throwR (collComparison (exColl x) (exColl arr) >>= collRequire)
  collation <- case rMeter r of
    Just m | op `notElem` ["=", "<>", "!="] -> throwR (envCollationM m coll)
    _ -> pure Nothing
  pure . (\e -> e {exNode = NCall (op ++ quant) [x, arr]}) . mkExpr tBool $ \m -> do
    operation m
    xv <- exRun x m
    av <- exRun arr m
    let cmp a b
          | isDecimalDatum a || isDecimalDatum b = compareM m a b
          | Just _ <- collation = collatedCompare m collation a b
          | otherwise = pure (compareValues a b)
    if isNull av then pure (nullOf tBool) else quantFold m cmp op (quant == "all") xv (elementsOf av)
  where
    literalSyntax e = case e of
      Lit _ _ -> True
      _ -> False
    isStringOrParam e = case e of
      Lit LString _ -> True
      Param _ -> True
      _ -> False

-- | `||`, `@>`, `<@`, `&&` over arrays; Nothing when neither operand is an array.
arrayBinary :: Resolver -> String -> Expr -> Expr -> IO (Maybe Expression)
arrayBinary r op a b
  | op `notElem` ["@>", "<@", "&&"] = pure Nothing
  | otherwise = do
      (x0, y0) <- containerOperands r a b
      arrayBinaryOn r op a b x0 y0

-- | Resolve a binary operator's operands; a bare `$N` beside an array, range, or named composite
-- takes that type (api.md §5).
containerOperands :: Resolver -> Expr -> Expr -> IO (Expression, Expression)
containerOperands r a b = do
  let isP e = case e of
        Param _ -> True
        _ -> False
      container e = tKind (exType e) `elem` [KArray, KRange, KComposite]
  case (isP a, isP b) of
    (True, False) -> do
      y <- resolve r b Nothing
      x <- resolve r a (if container y then Just (exType y) else Nothing)
      pure (x, y)
    (False, True) -> do
      x <- resolve r a Nothing
      y <- resolve r b (if container x then Just (exType x) else Nothing)
      pure (x, y)
    _ -> (,) <$> resolve r a Nothing <*> resolve r b Nothing

-- | arrayBinary over already-resolved operands (so a caller that resolved them first does not
-- resolve them again — nested chains would otherwise resolve exponentially).
arrayBinaryOn :: Resolver -> String -> Expr -> Expr -> Expression -> Expression -> IO (Maybe Expression)
arrayBinaryOn r op a b x0 y0 = do
      let isArr e = tKind (exType e) == KArray
      if not (isArr x0 || isArr y0)
        then pure Nothing
        else do
          let et = fromMaybe tUnknown (tElement (exType (if isArr x0 then x0 else y0)))
              arrT = exType (if isArr x0 then x0 else y0)
              -- a bare string literal is `unknown`: it reads as the array itself, never its element
              hint e syn = case syn of
                _ | isArr e || isNullLiteral syn -> pure e
                Lit LString _ -> resolve r syn (Just arrT)
                _ -> resolve r syn (Just et)
          x1 <- if isArr x0 then pure x0 else hint x0 a
          y1 <- if isArr y0 then pure y0 else hint y0 b
          if op == "||"
            then Just <$> concatArrays x1 y1 (isNullLiteral a) (isNullLiteral b)
            else do
              unless (isArr x1 && isArr y1) $ throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x1) ++ " " ++ op ++ " " ++ typeName (exType y1)))
              -- the containment operators are strict anyarray (array-functions.md §2.1); a bare
              -- literal constructor on the right adapts to the left side's array type
              let sameElem p q = fmap withoutModifiers (tElement (exType p)) == fmap withoutModifiers (tElement (exType q))
                  adaptable syn = case syn of
                    -- an untyped constructor re-resolves with the other side's type as its hint
                    -- (array-functions.md §2 two-pass literal adaptation): its literals adapt
                    ArrayCtor es Nothing -> not (null es)
                    _ -> False
              (x, y) <-
                if sameElem x1 y1
                  then pure (x1, y1)
                  else
                    if adaptable b
                      then ((,) x1 <$> resolve r b (Just (exType x1))) `catch` \(_ :: SqlError) -> pure (x1, y1)
                      else pure (x1, y1)
              let t = exType x
              unless (sameElem x y) $
                throwIO (undefinedFunction ("operator does not exist: " ++ typeName t ++ " " ++ op ++ " " ++ typeName (exType y)))
              -- containment compares elements: the operands' collations must combine (42P22)
              _ <- throwR (collComparison (exColl x) (exColl y) >>= collRequire)
              pure . Just . (\e -> e {exNode = NCall op [x, y]}) . mkExpr tBool $ \m -> do
                operation m
                xv <- exRun x m
                yv <- exRun y m
                if isNull xv || isNull yv
                  then pure (nullOf tBool)
                  else do
                    let xs = elementsOf xv
                        ys = elementsOf yv
                        mem v vs = not (isNull v) && any (\w -> not (isNull w) && compareValues v w == EQ) vs
                    pure . vBool $ case op of
                      "@>" -> all (`mem` xs) ys
                      "<@" -> all (`mem` ys) xs
                      _ -> any (`mem` ys) xs

-- | `||` dispatch over the cat / append / prepend overloads (array-functions.md §8.1).
concatArrays :: Expression -> Expression -> Bool -> Bool -> IO Expression
concatArrays x y xNull yNull = do
  let isArr e = tKind (exType e) == KArray
      elemT e = if isArr e then fromMaybe tUnknown (tElement (exType e)) else exType e
      bad = throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " || " ++ typeName (exType y)))
  -- the element type is the operands' common type (anycompatible, array-functions.md §2.1)
  ct <-
    if xNull
      then pure (elemT y)
      else if yNull then pure (elemT x) else either (const bad) pure (common (elemT x) (elemT y))
  when (tKind ct == KArray) bad
  (kind, t) <-
    if (isArr x || xNull) && (isArr y || yNull)
      then pure ("cat", tArray ct)
      else if isArr x then pure ("append", tArray ct) else pure ("prepend", tArray ct)
  let conv e v
        | isNull v = pure v
        | isArr e = if exType e == t then pure v else castValue Nothing v t
        | otherwise = if exType e == ct then pure v else castValue Nothing v ct
  pure . mkExpr t $ \m -> do
    operation m
    xv <- exRun x m >>= conv x
    yv <- exRun y m >>= conv y
    res <- case kind of
      "cat" -> arrayCat t xv yv
      "append" -> arrayAppend t xv yv
      _ -> arrayPrepend t xv yv
    growthCharge m (exConstant x && exConstant y) res

arrayAppend :: SqlType -> Value -> Value -> IO Value
arrayAppend t a e
  | isNull a || null (arrDims (arrOf a)) = pure (vArray t (SqlArr [1] [1] [e {vType = elemT}]))
  | length (arrDims (arrOf a)) /= 1 = throwIO (sqlError "22000" "argument must be empty or one-dimensional array")
  | otherwise = do
      let SqlArr [d] [lb] es = arrOf a
      -- the new subscript ub + 1 must be an i32 (22003); the grown array's lb + len must stay
      -- within it too (54000, PostgreSQL's ArrayCheckBounds)
      when (toInteger lb + toInteger d > 2147483647) $ throwIO (sqlError "22003" "value out of range for type i32")
      when (toInteger lb + toInteger d + 1 > 2147483647) $ throwIO (sqlError "54000" ("array upper bound is too large: " ++ show (toInteger lb + toInteger d)))
      pure (vArray t (SqlArr [d + 1] [lb] (es ++ [e {vType = elemT}])))
  where
    elemT = fromMaybe (vType e) (tElement t)

arrayPrepend :: SqlType -> Value -> Value -> IO Value
arrayPrepend t e a
  | isNull a || null (arrDims (arrOf a)) = pure (vArray t (SqlArr [1] [1] [e {vType = elemT}]))
  | length (arrDims (arrOf a)) /= 1 = throwIO (sqlError "22000" "argument must be empty or one-dimensional array")
  | otherwise = do
      let SqlArr [d] [lb] es = arrOf a
      when (toInteger lb - 1 < -2147483648) $ throwIO (sqlError "22003" "value out of range for type i32")
      pure (vArray t (SqlArr [d + 1] [lb] (e {vType = elemT} : es)))
  where
    elemT = fromMaybe (vType e) (tElement t)

arrayCat :: SqlType -> Value -> Value -> IO Value
arrayCat t a b
  | isNull a && isNull b = pure (nullOf t)
  | isNull a = pure (relabel t b)
  | isNull b = pure (relabel t a)
  | empty a = pure (relabel t b)
  | empty b = pure (relabel t a)
  | otherwise = do
      let SqlArr da la ea = arrOf a
          SqlArr db lb eb = arrOf b
          incompatible = throwIO (sqlError "2202E" "cannot concatenate incompatible arrays")
      (dims, lows) <-
        if length da == length db
          then if tail da == tail db && tail la == tail lb then pure (head da + head db : tail da, la) else incompatible
          else
            if length da == length db + 1
              then if tail da == db && tail la == lb then pure (head da + 1 : tail da, la) else incompatible
              else
                if length db == length da + 1
                  then if tail db == da && tail lb == la then pure (head db + 1 : tail db, lb) else incompatible
                  else incompatible
      when (toInteger (head lows) + toInteger (head dims) > 2147483647) $ throwIO (sqlError "54000" ("array lower bound is too large: " ++ show (head lows)))
      pure (vArray t (SqlArr dims lows (ea ++ eb)))
  where
    empty v = null (arrDims (arrOf v))

-- | The array function surface (array-functions.md §3, §8.2, §15); Nothing for other names.
arrayCall :: Resolver -> FuncCall -> IO (Maybe Expression)
arrayCall r f
  | name == "width_bucket", [opE, arrE] <- fArgs f = Just <$> widthBucketArray r opE arrE
  | name `elem` ["array_ndims", "cardinality", "array_dims"] = one $ \a -> do
      t <- pure (case name of "array_dims" -> tText; _ -> tI32)
      requireArray a
      pure (strict t [a] $ \[v] -> let x = arrOf v in case name of
        "array_ndims" -> if null (arrDims x) then nullOf tI32 else vInt tI32 (fromIntegral (length (arrDims x)))
        "cardinality" -> vInt tI32 (fromIntegral (length (arrElems x)))
        _ -> if null (arrDims x) then nullOf tText else vText (concat ["[" ++ show lb ++ ":" ++ show (lb + d - 1) ++ "]" | (lb, d) <- zip (arrLower x) (arrDims x)]))
  | name `elem` ["array_length", "array_lower", "array_upper"] = two $ \a d -> do
      requireArray a
      pure (strict tI32 [a, d] $ \[v, dv] ->
        let x = arrOf v
            k = fromIntegral (intOf dv)
         in if k < 1 || k > length (arrDims x)
              then nullOf tI32
              else vInt tI32 (fromIntegral (case name of
                "array_length" -> arrDims x !! (k - 1)
                "array_lower" -> arrLower x !! (k - 1)
                _ -> arrLower x !! (k - 1) + arrDims x !! (k - 1) - 1)))
  | name == "array_append" = binaryArr
  | name == "array_prepend" = do
      args <- polyArgs 1 0
      case args of
        [e, a] | tKind (exType a) == KArray -> do
          e' <- adapt e (fArgs f !! 0) (tElement (exType a))
          -- anycompatible: the common element type, as `||` (array-functions.md §2.1)
          Just <$> concatArrays e' a False False
        _ -> throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
  | name == "array_cat" = do
      args <- catArgs
      case args of
        [a, b] | tKind (exType a) == KArray || tKind (exType b) == KArray -> do
          unless (all (\(x, syn) -> tKind (exType x) == KArray || isNullLiteral syn) (zip [a, b] (fArgs f))) $
            throwIO (undefinedFunction ("function array_cat(" ++ typeName (exType a) ++ ", " ++ typeName (exType b) ++ ") does not exist"))
          Just <$> concatArrays a b (isNullLiteral (fArgs f !! 0)) (isNullLiteral (fArgs f !! 1))
        _ -> throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
  | name `elem` ["array_remove", "array_position", "array_positions"] = do
      args <- polyArgs 0 1
      case args of
        (a : e : rest) | tKind (exType a) == KArray -> do
          e' <- adapt e (fArgs f !! 1) (tElement (exType a))
          let resT = case name of
                "array_remove" -> exType a
                "array_position" -> tI32
                _ -> tArray tI32
          pure . Just . mkExpr resT $ \m -> do
            operation m
            av <- exRun a m
            ev <- exRun e' m
            start <- mapM (\x -> exRun x m) rest
            if isNull av
              then pure (nullOf resT)
              else do
                let x = arrOf av
                when (length (arrDims x) > 1) $ throwIO (featureNotSupported "searching for elements in multidimensional arrays is not supported")
                let lb = if null (arrLower x) then 1 else head (arrLower x)
                    same v = (isNull v && isNull ev) || (not (isNull v) && not (isNull ev) && compareValues v ev == EQ)
                    subs = [i | (i, v) <- zip [lb ..] (arrElems x), same v]
                case name of
                  "array_remove" -> let kept = [v | v <- arrElems x, not (same v)] in pure (vArray resT (if null kept then arrayEmpty else SqlArr [length kept] [lb] kept))
                  "array_position" -> do
                    s <- case start of
                      [sv] | isNull sv -> throwIO (sqlError "22004" "initial position must not be null")
                      [sv] -> pure (fromIntegral (intOf sv))
                      _ -> pure lb
                    pure (case filter (>= s) subs of
                      (i : _) -> vInt tI32 (fromIntegral i)
                      [] -> nullOf tI32)
                  _ -> pure (vArray resT (if null subs then arrayEmpty else arrayVector [vInt tI32 (fromIntegral i) | i <- subs]))
        _ -> throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
  | name == "array_replace" = do
      args <- argsWith
      case args of
        [a, e1, e2] | tKind (exType a) == KArray -> do
          f1 <- adapt e1 (fArgs f !! 1) (tElement (exType a))
          f2 <- adapt e2 (fArgs f !! 2) (tElement (exType a))
          pure . Just . mkExpr (exType a) $ \m -> do
            operation m
            av <- exRun a m
            fv <- exRun f1 m
            tv <- exRun f2 m
            if isNull av
              then pure av
              else do
                let x = arrOf av
                    same v = (isNull v && isNull fv) || (not (isNull v) && not (isNull fv) && compareValues v fv == EQ)
                    new = tv {vType = fromMaybe (vType tv) (tElement (exType a))}
                    matched = [v | v <- arrElems x, same v]
                -- an amplifier (cost.md §3): the input scan, then the exact output size, before building
                scalarInput m (payload av)
                guard m
                scalarOutput m (payload av + sum [valueBytes new - valueBytes v | v <- matched])
                guard m
                pure (vArray (exType a) x {arrElems = [if same v then tv {vType = vType v} else v | v <- arrElems x]})
        _ -> throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
  | name == "array_to_string" = do
      args <- argsWith
      case args of
        (a : d : rest) | tKind (exType a) == KArray -> pure . Just . mkExpr tText $ \m -> do
          operation m
          av <- exRun a m
          dv <- exRun d m
          nv <- mapM (\x -> exRun x m) rest
          if isNull av || isNull dv
            then pure (nullOf tText)
            else do
              let parts = [if isNull v then fmap textOf (nullText nv) else Just (render v) | v <- elementsOf av]
                  nullText [x] | not (isNull x) = Just x
                  nullText _ = Nothing
                  items = [p | Just p <- parts]
                  sep = textOf dv
                  -- an amplifier (cost.md §8.1): input scan, exact size, cap, charge, reserve, build
                  size = sum (map (toInteger . utf8Length) items) + toInteger (max 0 (length items - 1)) * toInteger (utf8Length sep)
              scalarInput m (payload av)
              guard m
              when (size > 0x3fffffff) $ throwIO (sqlError "54000" "requested length too large")
              scalarOutput m (fromInteger size)
              guard m
              pure (vText (intercalate sep items))
        -- an untyped first argument cannot determine the polymorphic type (42804)
        (a : _ : _) | tKind (exType a) == KUnknown || isBareString (head (fArgs f)) ->
          throwIO (typeMismatch "could not determine polymorphic type because input has type unknown")
        _ -> throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
  | name == "string_to_array" = do
      args <- forM (fArgs f) $ \a -> resolve r a (Just tText)
      unless (all ((`elem` [KText, KUnknown]) . tKind . exType) args) $
        throwIO (undefinedFunction ("function string_to_array(" ++ intercalate ", " (map (typeName . exType) args) ++ ") does not exist"))
      case args of
        (s : d : rest) -> pure . Just . mkExpr (tArray tText) $ \m -> do
          operation m
          sv <- exRun s m
          dv <- exRun d m
          nv <- mapM (\x -> exRun x m) rest
          if isNull sv
            then pure (nullOf (tArray tText))
            else do
              let str = textOf sv
                  pieces
                    | null str = []
                    | isNull dv = map (: []) str
                    | null (textOf dv) = [str]
                    | otherwise = splitOn (textOf dv) str
                  nullStr = case nv of
                    [x] | not (isNull x) -> Just (textOf x)
                    _ -> Nothing
                  vals = [if Just p == nullStr then nullOf tText else vText p | p <- pieces]
              scalarOutput m (fromIntegral (length str))
              pure (vArray (tArray tText) (if null vals then arrayEmpty else arrayVector vals))
        _ -> throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
  | otherwise = pure Nothing
  where
    name = fName f
    argsWith = forM (fArgs f) (resolveArg r)
    one k = do
      args <- argsWith
      case args of
        [a] -> Just <$> k a
        _ -> throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
    two k = do
      args <- argsWith
      case args of
        [a, b] -> Just <$> k a b
        _ -> throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
    requireArray a = do
      -- a bare NULL or an untyped parameter cannot fix anyarray (functions.md §9.1)
      untypedParam <- case map unwrap (take 1 (fArgs f)) of
        [Param i] -> isNothing <$> paramFixedType r i
        _ -> pure False
      when (tKind (exType a) == KUnknown || untypedParam) $
        throwIO (sqlError "42804" ("could not determine polymorphic type because input has type unknown"))
      unless (tKind (exType a) == KArray) $ throwIO (undefinedFunction ("function " ++ name ++ "(" ++ typeName (exType a) ++ ") does not exist"))
    isParamSyn syn = case unwrap syn of
      Param _ -> True
      _ -> False
    untypedSyn syn = isNullLiteral syn || isParamSyn syn
    -- the array argument at @ai@ is a bare NULL or a parameter: the element argument at @ei@ fixes
    -- its element type, text when it too is untyped (anycompatible, functions.md §9.1)
    polyArgs ai ei
      | length (fArgs f) > max ai ei && untypedSyn (fArgs f !! ai) = do
          let synE = fArgs f !! ei
          e0 <- resolve r synE Nothing
          e <- if tKind (exType e0) == KUnknown then resolve r synE (Just tText) else pure e0
          a <- resolve r (fArgs f !! ai) (Just (tArray (exType e)))
          forM (zip [0 :: Int ..] (fArgs f)) $ \(i, syn) -> if i == ai then pure a else if i == ei then pure e else resolve r syn Nothing
      | otherwise = argsWith
    catArgs = case fArgs f of
      [x, y]
        | untypedSyn x && untypedSyn y -> mapM (\syn -> resolve r syn (Just (tArray tText))) [x, y]
        | untypedSyn x -> do
            b <- resolve r y Nothing
            a <- resolve r x (if tKind (exType b) == KArray then Just (exType b) else Nothing)
            pure [a, b]
        | untypedSyn y -> do
            a <- resolve r x Nothing
            b <- resolve r y (if tKind (exType a) == KArray then Just (exType a) else Nothing)
            pure [a, b]
      _ -> argsWith
    strict t es k = mkExpr t $ \m -> do
      operation m
      vs <- mapM (\e -> exRun e m) es
      pure (if any isNull vs then nullOf t else k vs)
    call2 t a b k = mkExpr t $ \m -> do
      operation m
      x <- exRun a m
      y <- exRun b m
      k x y
    -- a growth kernel (cost.md §3 "scalar_byte"): charges its result's payload unless constant
    growth2 t a b k = mkExpr t $ \m -> do
      operation m
      x <- exRun a m
      y <- exRun b m
      k x y >>= growthCharge m (exConstant a && exConstant b)
    binaryArr = do
      args <- polyArgs 0 1
      case args of
        [a, e] | tKind (exType a) == KArray -> do
          e' <- adapt e (fArgs f !! 1) (tElement (exType a))
          Just <$> concatArrays a e' False False
        _ -> throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
    isBareString syn = case syn of
      Lit LString _ -> True
      _ -> False
    adapt e syn hint = case (syn, hint) of
      (Lit _ _, Just h) -> resolve r syn (Just h)
      (Param _, Just h) -> resolve r syn (Just h)
      _ -> pure e
    render v = case vDatum v of
      DText s -> s
      DBool b -> if b then "t" else "f"
      _ -> renderValue utcZone v
    splitOn sep s = go s
      where
        go str = case breakOn str of
          (a, Nothing) -> [a]
          (a, Just rest) -> a : go rest
        breakOn str = search [] str
        search acc rest
          | take (length sep) rest == sep = (reverse acc, Just (drop (length sep) rest))
          | null rest = (reverse acc, Nothing)
          | otherwise = search (head rest : acc) (tail rest)

-- | unnest(anyarray): one row per flattened element (array-functions.md §9).
unnestRows :: Meter -> Value -> (Value -> IO Bool) -> IO ()
unnestRows m v emit = go (elementsOf v)
  where
    go [] = pure ()
    go (e : rest) = do
      guard m
      chargeN m costGeneratedRow
      c <- emit e
      when c (go rest)

_unusedArrays :: (IORef Int -> IO Int, Maybe Int -> Bool)
_unusedArrays = (readIORef, isJust)

-- | A quantified array comparison charges decimal_work per decimal element compare but no
-- varlen_compare (the text/bytea scan unit is the binary comparison node's alone).
isDecimalDatum :: Value -> Bool
isDecimalDatum v = case vDatum v of
  DDec _ -> True
  _ -> False

-- | width_bucket(operand, thresholds) (array-functions.md §14): the count of thresholds <= operand
-- by binary search over an assumed-sorted one-dimensional array; one operator_eval per step plus
-- the comparison's own work.
widthBucketArray :: Resolver -> Expr -> Expr -> IO Expression
widthBucketArray r opE arrE = do
  when (isNullLiteral opE && isNullLiteral arrE) $ throwIO (sqlError "42P18" "could not determine polymorphic type because input has type unknown")
  (x, arr) <-
    if (isNullLiteral opE || isAdaptable opE) && not (isNullLiteral arrE)
      then do
        a <- resolve r arrE Nothing
        x <- resolve r opE (tElement (exType a))
        pure (x, a)
      else do
        x <- resolve r opE Nothing
        -- a bare ARRAY[…] / literal adapts to the operand's type when it can (anycompatible)
        a <-
          if isNullLiteral arrE || adaptableArray arrE
            then resolve r arrE (Just (tArray (exType x))) `catch` \(_ :: SqlError) -> resolve r arrE Nothing
            else resolve r arrE Nothing
        pure (x, a)
  let missing = undefinedFunction ("function width_bucket(" ++ typeName (exType x) ++ ", " ++ typeName (exType arr) ++ ") does not exist")
  unless (tKind (exType arr) == KArray && tKind (exType x) /= KArray) $ throwIO missing
  let et = fromMaybe tUnknown (tElement (exType arr))
  x <- if isFloat et && isNumeric (exType x) && not (isFloat (exType x))
       then coerceArg r x tF64 else pure x
  either (const (throwIO missing)) pure (compatible (exType x) et)
  either (const (throwIO missing)) pure (requireComparable et)
  when (incomparable et) $ throwIO missing
  coll <- throwR (collComparison (exColl x) (exColl arr) >>= collRequire)
  collation <- case rMeter r of
    Just m -> throwR (envCollationM m coll)
    Nothing -> pure Nothing
  pure . (\e -> e {exNode = NCall "width_bucket" [x, arr]}) . mkExpr tI32 $ \m -> do
    operation m
    -- operand then thresholds, both evaluated before a NULL one yields NULL (functions.md §3,
    -- array-functions.md §14.1)
    xv <- exRun x m
    av <- exRun arr m
    if isNull xv
      then pure (nullOf tI32)
      else do
        if isNull av
          then pure (nullOf tI32)
          else do
            let a = arrOf av
            when (length (arrDims a) > 1) $ throwIO (sqlError "2202E" "thresholds must be one-dimensional array")
            when (any isNull (arrElems a)) $ throwIO (sqlError "22004" "thresholds array must not contain NULLs")
            let es = arrElems a
                n = length es
                nanOperand = case vDatum xv of
                  DFloat d -> isNaN d
                  _ -> False
                cmp p q = if isDecimalDatum p || isDecimalDatum q then compareM m p q else collatedCompare m collation p q
                search lo hi
                  | lo >= hi = pure lo
                  | otherwise = do
                      let mid = (lo + hi) `div` 2
                      operation m
                      o <- cmp xv (es !! mid)
                      if o == LT then search lo mid else search (mid + 1) hi
            res <- if nanOperand then pure n else search 0 n
            pure (vInt tI32 (fromIntegral res))
  where
    adaptableArray e = case e of
      ArrayCtor _ _ -> True
      Lit LString _ -> True
      Param _ -> True
      _ -> False
