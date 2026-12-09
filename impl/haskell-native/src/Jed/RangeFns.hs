-- | The range function and operator surface (spec/design/range-functions.md): the accessors (RF1),
-- the per-type constructors (RF2), the eight boolean operators (RF3), and the set operators
-- `+ * -` with range_merge (RF4). Every call / operator node charges one operator_eval.
module Jed.RangeFns
  ( rangeCall
  , rangeBinary
  , rangeArith
  ) where

import Control.Exception (throwIO)
import Control.Monad (unless, when)
import Data.IORef (writeIORef)
import Jed.Ast
import Jed.AstUtil
import Jed.Arrays (arrayBinaryOn, containerOperands)
import Jed.Casts (castValue, throwR)
import Jed.Compare
import Jed.Error
import Jed.Expr
import Jed.Meter
import Jed.Resolve (resolve, resolveArg)
import Data.IORef (writeIORef)
import Jed.Types
import Jed.Value
import Jed.Verbose (spellBinary)

isRange :: SqlType -> Bool
isRange t = tKind t == KRange

rangeOf :: Value -> SqlRange
rangeOf v = case vDatum v of
  DRange r -> r
  _ -> rangeEmpty

elemOf :: SqlType -> SqlType
elemOf t = maybe tUnknown id (tElement t)

-- | The constructor name → its element type (int4range / int8range are aliases).
ctorElement :: String -> Maybe SqlType
ctorElement = \case
  "i32range" -> Just tI32
  "int4range" -> Just tI32
  "i64range" -> Just tI64
  "int8range" -> Just tI64
  "numrange" -> Just tDecimal
  "tsrange" -> Just tTimestamp
  "tstzrange" -> Just tTimestamptz
  "daterange" -> Just tDate
  _ -> Nothing

notExist :: String -> SqlError
notExist n = undefinedFunction ("function " ++ n ++ " does not exist")

-- | Accessors, constructors and range_merge; Nothing for other names (or a non-range accessor
-- argument, so lower/upper fall through to the text functions).
rangeCall :: Resolver -> FuncCall -> IO (Maybe Expression)
rangeCall r f = case fName f of
  n | Just et <- ctorElement n -> do
    unless (length (fArgs f) `elem` [2, 3]) $ throwIO (notExist n)
    bounds <- mapM (\a -> resolve r a (Just et)) (take 2 (fArgs f))
    flags <- mapM (\a -> resolve r a (Just tText)) (drop 2 (fArgs f))
    mapM_ (\b -> unless (assignable (exType b) et) $ throwIO (notExist n)) bounds
    mapM_ (\x -> unless (tKind (exType x) `elem` [KText, KUnknown]) $ throwIO (notExist n)) flags
    let rt = tRange et
    pure . Just . (\e -> e {exNode = NCall n (bounds ++ flags), exConstant = all exConstant (bounds ++ flags)}) . mkExpr rt $ \m -> do
      operation m
      bs <- mapM (\b -> exRun b m) bounds
      (li, ui) <- case flags of
        [] -> pure (True, False)
        (fe : _) -> do
          fv <- exRun fe m
          when (isNull fv) $ throwIO (sqlError "22000" "range constructor flags argument must not be null")
          case textOf fv of
            "[]" -> pure (True, True)
            "[)" -> pure (True, False)
            "(]" -> pure (False, True)
            "()" -> pure (False, False)
            _ -> throwIO (sqlError "42601" "invalid range bound flags")
      vals <- mapM (\b -> if isNull b then pure Nothing else Just <$> castValue (Just m) b et) bs
      rg <- throwR (rangeCreate et (head vals) (vals !! 1) li ui)
      pure (Value rt (DRange rg))
  n | n `elem` ["lower", "upper", "isempty", "lower_inc", "upper_inc", "lower_inf", "upper_inf"], [a] <- fArgs f -> do
    x <- resolveArg r a
    let untyped = tKind (exType x) == KUnknown || ((case unwrap a of Param _ -> True; _ -> False) && not (isRange (exType x)))
    when (untyped && n `notElem` ["lower", "upper"]) $
      throwIO (sqlError "42804" "could not determine polymorphic type because input has type unknown")
    if not (isRange (exType x))
      -- the text lower/upper reuses this resolution of its argument (one probe per call)
      then if n `elem` ["lower", "upper"] then writeIORef (rArgMemo r) (Just (a, x)) >> pure Nothing else throwIO (notExist (n ++ "(" ++ typeName (exType x) ++ ")"))
      else do
        let et = elemOf (exType x)
            rt = if n `elem` ["lower", "upper"] then et else tBool
        pure . Just . (\e -> e {exNode = NCall n [x], exConstant = exConstant x}) . mkExpr rt $ \m -> do
          operation m
          v <- exRun x m
          if isNull v
            then pure (nullOf rt)
            else do
              let rg = rangeOf v
                  b = vBool
              pure $ case n of
                "lower" -> maybe (nullOf et) id (if rgEmpty rg then Nothing else rgLower rg)
                "upper" -> maybe (nullOf et) id (if rgEmpty rg then Nothing else rgUpper rg)
                "isempty" -> b (rgEmpty rg)
                "lower_inc" -> b (not (rgEmpty rg) && rgLowerInc rg)
                "upper_inc" -> b (not (rgEmpty rg) && rgUpperInc rg)
                "lower_inf" -> b (not (rgEmpty rg) && maybe True (const False) (rgLower rg))
                _ -> b (not (rgEmpty rg) && maybe True (const False) (rgUpper rg))
  "range_merge" -> do
    let untypedSyn syn = case unwrap syn of
          Param _ -> True
          Lit LWord "null" -> True
          _ -> False
    args <- case fArgs f of
      [p, q]
        | untypedSyn p && untypedSyn q -> throwIO (sqlError "42804" "could not determine polymorphic type because input has type unknown")
        | untypedSyn p -> do
            y <- resolve r q Nothing
            x <- resolve r p (Just (exType y))
            pure [x, y]
        | untypedSyn q -> do
            x <- resolve r p Nothing
            y <- resolve r q (Just (exType x))
            pure [x, y]
      _ -> mapM (\a -> resolve r a Nothing) (fArgs f)
    case args of
      [x, y] | isRange (exType x) && exType x == exType y -> Just <$> setNode "range_merge" x y
      _ -> throwIO (notExist "range_merge")
  _ -> pure Nothing
  where
    assignable from to
      | from == to || tKind from == KUnknown = True
      | isInteger from && isInteger to = True
      | isInteger from && tKind to == KDecimal = True
      | otherwise = tKind from == tKind to

-- | The RF3 boolean operators; @> <@ && only when a range operand is present.
rangeBinary :: Resolver -> String -> Expr -> Expr -> IO (Maybe Expression)
rangeBinary r op a b
  | op `notElem` ["@>", "<@", "&&", "<<", ">>", "&<", "&>", "-|-"] = pure Nothing
  | otherwise = do
      (x0, y0) <- containerOperands r a b
      let xr = isRange (exType x0)
          yr = isRange (exType y0)
      if not (xr || yr)
        then
          if op `elem` ["<<", ">>", "&<", "&>", "-|-"]
            then throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x0) ++ " " ++ op ++ " " ++ typeName (exType y0)))
            else arrayBinaryOn r op a b x0 y0
        else do
          -- an element operand (or untyped literal) adapts to the range's element / type
          -- a bare string literal is `unknown`: it reads as the range itself (types.md §5)
          let strLit e = case e of
                Lit LString _ -> True
                _ -> False
          x <- if xr then pure x0 else if op == "<@" && yr && not (strLit a) then resolve r a (Just (elemOf (exType y0))) else resolve r a (Just (exType y0))
          y <- if yr then pure y0 else if op == "@>" && xr && not (strLit b) then resolve r b (Just (elemOf (exType x0))) else resolve r b (Just (exType x0))
          let xt = exType x
              yt = exType y
              elemSide = (op == "@>" && isRange xt && not (isRange yt)) || (op == "<@" && isRange yt && not (isRange xt))
          unless (if elemSide then True else isRange xt && isRange yt && elemOf xt == elemOf yt) $
            throwIO (undefinedFunction ("operator does not exist: " ++ typeName xt ++ " " ++ op ++ " " ++ typeName yt))
          let rgT = if isRange xt then xt else yt
          pure . Just . (\e -> e {exNode = NCall op [x, y], exConstant = exConstant x && exConstant y}) . mkExpr tBool $ \m -> do
            operation m
            xv <- exRun x m
            yv <- exRun y m
            if isNull xv || isNull yv
              then pure (nullOf tBool)
              else do
                let ra = rangeOf xv
                    rb = rangeOf yv
                    point v = castValue (Just m) v (elemOf rgT)
                vBool <$> case op of
                  "@>" | elemSide -> rangeContainsPoint ra <$> point yv
                  "<@" | elemSide -> (`rangeContainsPoint'` rb) <$> point xv
                  "@>" -> pure (rangeContains ra rb)
                  "<@" -> pure (rangeContains rb ra)
                  "&&" -> pure (rangeOverlaps ra rb)
                  "<<" -> pure (rangeBefore ra rb)
                  ">>" -> pure (rangeBefore rb ra)
                  "&<" -> pure (not (rgEmpty ra) && not (rgEmpty rb) && rangeUpperCmp ra rb /= GT)
                  "&>" -> pure (not (rgEmpty ra) && not (rgEmpty rb) && rangeLowerCmp ra rb /= LT)
                  _ -> pure (rangeAdjacent ra rb)
  where
    rangeContainsPoint' p rg = rangeContainsPoint rg p

-- | The RF4 set operators over resolved operands; Nothing when neither operand is a range.
rangeArith :: String -> Expression -> Expression -> IO (Maybe Expression)
rangeArith op x y
  | op `notElem` ["+", "-", "*"] || not (isRange (exType x) || isRange (exType y)) = pure Nothing
  | otherwise = do
      let xt = exType x
          yt = exType y
          ok = isRange xt && (yt == xt || tKind yt == KUnknown) || isRange yt && tKind xt == KUnknown
      unless ok $ throwIO (undefinedFunction ("operator does not exist: " ++ typeName xt ++ " " ++ op ++ " " ++ typeName yt))
      Just <$> setNode op x y

setNode :: String -> Expression -> Expression -> IO Expression
setNode op x y = do
  let rt = if isRange (exType x) then exType x else exType y
  pure . (\e -> e {exNode = NAdmitted "arith" [x, y], exConstant = exConstant x && exConstant y, exSpell = Just (spellBinary op x y)}) . mkExpr rt $ \m -> do
    operation m
    xv <- exRun x m
    yv <- exRun y m
    if isNull xv || isNull yv
      then pure (nullOf rt)
      else do
        let ra = rangeOf xv
            rb = rangeOf yv
        res <- case op of
          "+" -> throwR (rangeUnion True ra rb)
          "range_merge" -> throwR (rangeUnion False ra rb)
          "*" -> pure (rangeIntersection ra rb)
          _ -> throwR (rangeSubtract ra rb)
        pure (Value rt (DRange res))
