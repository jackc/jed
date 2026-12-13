-- | The expression resolver: parse tree → typed evaluation kernels (types.md, functions.md,
-- cost.md §3). Operator families outside the core (JSON, ranges, arrays, regex, temporal, …) plug in
-- through 'Hooks'.
--
-- Evaluation is strict and pre-order, LHS before RHS, because the spec pins it: cost.md §3 "Eager
-- operands, except the sanctioned short-circuits". The sanctioned short-circuits (AND/OR, CASE,
-- COALESCE) are the only places an operand may go unevaluated.
module Jed.Resolve
  ( newResolver
  , hostRegistry
  , hostCall
  , hostCastExpr
  , coerceArg
  , childResolver
  , resolve
  , windowArity
  , resolveArg
  , paramFixedType
  , inParamClause
  , resolveFolded
  , resolveType
  , predicate
  , filterPredicate
  , writtenPredicate
  , common
  , compatible
  , numericType
  , requireComparable
  , compareM
  , collatedCompare
  , envCollationM
  , widenFloat
  , negateBool
  , parseIntegerLiteral
  , isIntegral
  , foldExpression
  , foldWith
  , touched
  , markTouched
  , lookupName
  , exprNodes
  , exprCorrelated
  , literalAdapts
  , isBareString
  , isParamSyntax
  , stripBpchar
  ) where

import Control.Exception (catch, finally, throwIO, try)
import Control.Monad (forM, forM_, unless, when, zipWithM)
import Data.Bits (shiftL)
import Data.Char (digitToInt, isDigit, isHexDigit)
import Data.IORef
import qualified Data.Map.Strict as MS
import qualified Data.IntSet as IS
import qualified Data.IntMap.Strict as IM
import Data.Int (Int64)
import Data.List (findIndex, intercalate, isPrefixOf, sort, sortBy)
import Data.Maybe (fromMaybe, isJust, isNothing)
import Data.Ord (comparing)
import GHC.Float (float2Double)
import Jed.Ast
import Jed.AstUtil
import Jed.Casts
import Jed.Gen.ArgCoercion (argCoercions)
import Jed.Compare
import Jed.Decimal
import Jed.Error
import Jed.Lexer (operatorSymbol)
import Jed.Expr
import Jed.Functions (scalarCall, normalizeNamed, callOrigins)
import Jed.Gen.Costs
import Jed.Gen.Functions (FunctionFact (..), functionFacts)
import Jed.JsonCore
import Jed.Meter
import Jed.Payload (payload)
import Jed.Temporal (isClockDate)
import Jed.Types
import Jed.Value
import Jed.Verbose (spell, spellBinary, spellCall)
import Jed.Collation
import Jed.Env
import Jed.Host
import Jed.Zone (utcZone)
import qualified Data.ByteString as B
import Jed.JsonTypes
import Jed.Render (renderValue)
import Jed.Utf8 (utf8Length)

newResolver :: [Value] -> [Binding] -> Frame -> Maybe Resolver -> Hooks -> Maybe Meter -> IO Resolver
newResolver args bs frame outer hooks meter = do
  t <- newIORef IS.empty
  lr <- newIORef 0
  orr <- newIORef 0
  oref <- newIORef False
  fold <- newIORef False
  frames <- newIORef []
  hc <- newIORef 0
  memo <- newIORef Nothing
  subst <- newIORef []
  pure
    Resolver
      { rHostCalls = hc
      , rArgMemo = memo
      , rSubst = subst
      , rArgs = args
      , rBindings = bs
      , rFrame = frame
      , rOuter = outer
      , rHooks = hooks
      , rMeter = meter
      , rTouched = t
      , rForbidden = IS.empty
      , rLocalReads = lr
      , rOuterReads = orr
      , rOuterReference = oref
      , rGrouped = []
      , rPersisted = False
      , rExcludedNames = []
      , rExcludedAlias = Nothing
      , rOnCorrelated = pure ()
      , rTouchObserver = \_ -> pure ()
      , rExplainProbe = False
      , rFold = fold
      , rCollFrames = frames
      , rVirtual = IM.empty
      , rFromLeft = False
      , rSameLevelOuter = False
      }

-- | A nested scope (subquery) over the given bindings and frame.
childResolver :: Resolver -> [Binding] -> Frame -> IO Resolver
childResolver parent bs frame = newResolver (rArgs parent) bs frame (Just parent) (rHooks parent) (rMeter parent)

touched :: Resolver -> IO IS.IntSet
touched r = readIORef (rTouched r)

markTouched :: Resolver -> Int -> IO ()
markTouched r i = do
  when (IS.member i (rForbidden r)) $ throwIO (sqlError "42P10" "invalid reference to FROM-clause entry for table")
  modifyIORef' (rLocalReads r) (+ 1)
  modifyIORef' (rTouched r) (IS.insert i)
  rTouchObserver r i

-- | Resolve with plan-time constant folding on (planner.md §3.7: filters, HAVING, select items, keys).
resolveFolded :: Resolver -> Expr -> Maybe SqlType -> IO Expression
resolveFolded r e ctx = do
  old <- readIORef (rFold r)
  writeIORef (rFold r) True
  x <- resolve r e ctx `catch` \(err :: SqlError) -> writeIORef (rFold r) old >> throwIO err
  writeIORef (rFold r) old
  pure x

resolve :: Resolver -> Expr -> Maybe SqlType -> IO Expression
resolve r syntax context0 = do
  subs <- readIORef (rSubst r)
  case if null subs then Nothing else lookup syntax subs of
    Just e -> pure e
    Nothing -> resolve' r syntax context0

resolve' :: Resolver -> Expr -> Maybe SqlType -> IO Expression
resolve' r syntax context0 = do
  let keepsContext = case syntax of
        Lit _ _ -> True
        Param _ -> True
        ArrayCtor _ _ -> True
        RowCtor _ -> True
        Conditional {} -> True
        Stored _ _ -> True
        Collate _ _ -> True
        _ -> False
      context = if keepsContext then context0 else Nothing
  modifyIORef' (rCollFrames r) ([] :)
  let pop = modifyIORef' (rCollFrames r) (drop 1)
  e <- resolveInner r syntax context `catch` \(err :: SqlError) -> pop >> throwIO err
  frame <- head <$> readIORef (rCollFrames r)
  pop
  -- collation derivation for collatable results, from the children just resolved
  coll <- deriveCollationWith frame r syntax e
  modifyIORef' (rCollFrames r) (\fs -> case fs of
    (f : rest) -> ((syntax, coll) : f) : rest
    [] -> [])
  let e' = e {exColl = coll, exConstant = exConstant e || constantSyntax syntax}
  -- a bpchar in a text slot takes the implicit bpchar → text cast, stripping its padding (bpchar.md §6)
  if context0 == Just tText && tKind (exType e') == KBpchar then foldWith r (stripBpchar e') else pure e'

-- | The implicit bpchar → text cast: trailing spaces stripped (bpchar.md §6), one operator_eval.
stripBpchar :: Expression -> Expression
stripBpchar e
  | tKind (exType e) /= KBpchar = e
  | otherwise =
      (mkExpr tText $ \m -> do
          operation m
          v <- exRun e m
          pure (if isNull v then nullOf tText else vText (cmpText v)))
        {exNode = NAdmitted "cast" [e], exConstant = exConstant e, exColl = exColl e}

deriveCollation :: Resolver -> Expr -> Expression -> IO Coll
deriveCollation = deriveCollationWith []

deriveCollationWith :: [(Expr, Coll)] -> Resolver -> Expr -> Expression -> IO Coll
deriveCollationWith frame r syntax e
  | not (collatable (exType e)) = pure collNone
  | otherwise = case syntax of
      ColName _ -> pure (exColl e)
      Collate _ _ -> pure (exColl e)
      Stored _ _ -> pure (exColl e)
      Subquery _ -> pure (exColl e)
      _
        | rPersisted r && not (isConcat syntax) -> pure collNone
        | otherwise -> do
            let kids = case syntax of
                  Conditional _ arms o -> map snd arms ++ [o]
                  Cast v _ -> [v]
                  Call f -> fArgs f
                  _ -> children syntax
            if null kids
              then pure (exColl e)
              else do
                cs <- forM kids $ \k0 -> do
                  let k = case k0 of NamedArg _ v -> v; Unary "variadic" v -> v; _ -> k0
                  case lookup k frame of
                    Just c -> pure c
                    Nothing -> exColl <$> resolve r k Nothing
                let castToText = case syntax of Cast _ _ -> tKind (exType e) == KText && tMaxLength (exType e) < 0; _ -> False
                -- a plain ::text cast passes its operand's collation through unchanged (a conflict a
                -- set operation passed on stays one)
                if castToText then pure (head cs) else
                  throwR $ foldl (\acc c -> acc >>= \a -> if cInheritedMissing c then Right a else collMerge a c) (Right collNone) cs
  where
    isConcat (Binary "||" _ _) = True
    isConcat _ = False

constantSyntax :: Expr -> Bool
constantSyntax = \case
  Extrema _ as -> all constantSyntax as
  Stored _ e -> constantSyntax e
  Lit _ _ -> True
  Param _ -> True
  Cast (Lit LString t) tn | tnName tn == "date" && isClockDate t -> False
  Cast v _ -> constantSyntax v
  RowCtor vs -> all constantSyntax vs
  Field b _ -> constantSyntax b
  ArrayCtor vs Nothing -> all constantSyntax vs
  Access b subs -> constantSyntax b && all (\s -> maybe True constantSyntax (subLo s) && maybe True constantSyntax (subHi s)) subs
  Quantified _ s _ (Just a) Nothing -> constantSyntax s && constantSyntax a
  Unary _ v -> constantSyntax v
  Binary _ a b -> constantSyntax a && constantSyntax b
  Between s l h _ -> constantSyntax s && constantSyntax l && constantSyntax h
  In s vs Nothing _ -> constantSyntax s && all constantSyntax vs
  Call f -> all constantSyntax (fArgs f) && fName f `notElem` ["now", "clock_timestamp", "current_timestamp", "current_date", "localtimestamp", "localtime", "uuidv4", "gen_random_uuid", "uuidv7", "nextval", "setval", "currval", "lastval", "current_setting"]
  Conditional i arms o -> maybe True constantSyntax i && all (constantSyntax . fst) arms && all (constantSyntax . snd) arms && constantSyntax o
  _ -> False

-- | Integer tokens include the unsigned magnitude of the minimum i64 (types.md §6).
parseIntegerLiteral :: String -> Result Integer
parseIntegerLiteral text =
  let neg = take 1 text == "-"
      mag0 = if neg then drop 1 text else text
      (radix, mag) = case mag0 of
        ('0' : c : rest) | c `elem` ("xX" :: String) -> (16, rest)
        ('0' : c : rest) | c `elem` ("oO" :: String) -> (8, rest)
        ('0' : c : rest) | c `elem` ("bB" :: String) -> (2, rest)
        _ -> (10 :: Integer, mag0)
      v = foldl (\a c -> a * radix + toInteger (digitToInt c)) 0 mag
   in if not (all isHexDigit mag) || null mag
        then Left (syntaxError "invalid integer literal")
        else
          if v > 2 ^ (63 :: Int)
            then Left (syntaxError "integer literal magnitude exceeds 2^63")
            else
              Right (if neg then negate v else v)

isIntegral :: SqlType -> Bool
isIntegral = isInteger

resolveType :: Resolver -> TypeName -> IO SqlType
resolveType r tn = do
  -- time with time zone is not implemented, a decision (time.md)
  when (tnName tn == "timetz") $ throwIO (featureNotSupported "type time with time zone is not supported")
  base <- case namedType (tnName tn) of
    Right t -> pure t
    Left err -> do
      named <- hkNamedType (rHooks r) (tnName tn)
      maybe (throwIO err) pure named
  case tDomainDef base of
    Just def -> do
      -- a domain reads as its fully resolved base plus the use (domain.md §2)
      when (tnPrecision tn /= -1 || tnInterval tn /= 0) $ throwIO (syntaxError ("type modifier is not allowed for type \"" ++ tnName tn ++ "\""))
      let b = (ddBase def) {tDomain = Just (tnName tn)}
      when (tnDims tn /= 0 && tKind b == KArray) $ throwIO (featureNotSupported ("arrays of domain " ++ tnName tn ++ " over an array type are not supported"))
      pure (if tnDims tn /= 0 then tArray b else b)
    Nothing -> resolveType' r tn base

resolveType' :: Resolver -> TypeName -> SqlType -> IO SqlType
resolveType' _ tn base = do
  t1 <-
    if tKind base == KInterval
      then do
        let t = if tnInterval tn /= 0 || tnPrecision tn >= 0 then tIntervalQ (tnInterval tn) (tnPrecision tn) else base
        pure t
      else
        if tnPrecision tn /= -1
          then case tKind base of
            KDecimal -> do
              let p = tnPrecision tn
                  s = tnScale tn
              when (p < 1 || p > 1000) $ throwIO (sqlError "22023" ("NUMERIC precision " ++ show p ++ " must be between 1 and 1000"))
              when (s < -1000 || s > 1000) $ throwIO (sqlError "22023" ("NUMERIC scale " ++ show s ++ " must be between -1000 and 1000"))
              pure (tDecimalMod p s)
            KText -> do
              let n = tnPrecision tn
              when (n < 1 || n > 10485760) $ throwIO (sqlError "22023" "length for type varchar must be at least 1")
              pure (tVarchar n)
            KBpchar -> do
              let n = tnPrecision tn
              when (n < 1 || n > 10485760) $ throwIO (sqlError "22023" "length for type char must be at least 1")
              when (tnScale tn > 0) $ throwIO (syntaxError "syntax error: char accepts only one length modifier")
              pure (tBpcharN n)
            KTimestamp -> pure (tTimestampP False (tnPrecision tn))
            KTimestamptz -> pure (tTimestampP True (tnPrecision tn))
            KTime -> pure (tTimeP (tnPrecision tn))
            KHost | Just ht <- tHost base >>= hiTypmod -> hostTypmodIn base ht (tnMods tn)
            _ -> throwIO (featureNotSupported ("type modifier is not allowed for type \"" ++ tnName tn ++ "\""))
          else pure base
  pure (if tnDims tn /= 0 then tArray t1 else t1)

-- | A host type's modifiers through its typmod_in (host-types.md §2.5): its error as is, a negative
-- typmod 22023; a class rule's result must be a class of the registered lane value.
hostTypmodIn :: SqlType -> HostTypmod -> [Int] -> IO SqlType
hostTypmodIn base ht mods = do
  let name = typeName base
  m <- either (\(c, msg) -> throwIO (sqlError c msg)) pure (htIn ht (map toInteger mods))
  when (m < 0) $ throwIO (sqlError "22023" ("typmod_in for type " ++ name ++ " returned a negative typmod"))
  case (htClassRule ht, hiClass <$> tHost base) of
    (Just rule, Just reg) -> do
      let c = rule m
          intClass x = x `elem` [HcInt16, HcInt32, HcInt64]
          ok = case c of
            HcBytes n -> reg `notElem` [HcInt16, HcInt32, HcInt64, HcBool] && n >= 1 && n <= 255
            HcVarbytes -> reg `notElem` [HcInt16, HcInt32, HcInt64, HcBool]
            _ -> intClass c && intClass reg
      unless ok $ throwIO (sqlError "22023" ("class rule for type " ++ name ++ " returned class " ++ show c))
    _ -> pure ()
  pure base {tMaxLength = m}

resolveInner :: Resolver -> Expr -> Maybe SqlType -> IO Expression
resolveInner r syntax context = case syntax of
  Extrema "nullif" as -> nullIf r as
  Extrema k as -> extrema r k as
  JsonSql j -> hkJsonSql (rHooks r) r j
  WindowCall {} -> throwIO (sqlError "42P20" "window functions are not allowed here")
  Collate v name -> do
    val <- resolve r v (if isNothing context && isNullLit v then Just tText else context)
    unless (collatable (exType val)) $ throwIO (typeMismatch "collations are not supported by this type")
    case rMeter r of
      Just _ -> pure ()
      Nothing -> pure ()
    pure val {exColl = collExplicit name}
  Stored _ e -> resolve r e context
  Unparsed d -> throwIO (unparsedError d)
  Paren e -> resolve r e context
  Subquery q -> hkSubquery (rHooks r) r syntax q False
  Exists q -> hkSubquery (rHooks r) r syntax q True
  ArrayCtor vs q -> do
    e <- hkArrayCtor (rHooks r) r vs q context
    pure e
  Quantified op s q (Just arr) Nothing -> hkQuantArray (rHooks r) r op s q arr
  Quantified op s q _ (Just st) -> hkQuantified (rHooks r) r op s q st
  RowCtor vs -> hkRowCtor (rHooks r) r vs context False
  Field b n -> hkField (rHooks r) r b n
  Access b subs -> hkAccess (rHooks r) r b subs
  Lit k text -> literal r k text context
  ColName parts -> do
    m <- lookupName r parts
    case m of
      Just e -> pure e
      Nothing -> throwIO (undefinedColumn ("column \"" ++ joinDots parts ++ "\" does not exist"))
  Param i -> parameter r i context
  Cast v tn -> castExpr r v tn
  Unary op v -> unary r op v
  Binary op a b -> binary r op a b False
  Between s lo hi neg -> do
    e <- binary r "and" (Binary ">=" s lo) (Binary "<=" s hi) False
    if neg then negateBool r e else pure e
  In s vs0 Nothing neg -> do
    -- the list unifies with its subject first (bpchar.md §5): a bpchar subject reads text items as bpchar
    subjBp <- case unwrap s of
      Lit _ _ -> pure False
      Param _ -> pure False
      _ -> (\e -> tKind (exType e) == KBpchar) <$> resolve r s Nothing
    vs <-
      if not subjBp
        then pure vs0
        else forM vs0 $ \c -> case unwrap c of
          Lit _ _ -> pure c
          Param _ -> pure c
          _ -> do
            e <- resolve r c Nothing
            pure (if tKind (exType e) == KText then Cast c (TypeName "bpchar" (-1) (-1) 0 0 []) else c)
    -- the list folds as its left-deep OR chain bottom-up (cost.md §7f, planner.md §3.7): while the
    -- folded prefix is one operand, `prefix OR o` folds as an OR does; once it is a chain, only a
    -- constant FALSE operand drops
    let boolConst x = case exFolded x of
          Just v | isNull v || tKind (vType v) == KBool -> Just v
          _ -> Nothing
        isTrue v = not (isNull v) && boolOf v
        isFalse v = not (isNull v) && not (boolOf v)
        orPair a b = case (boolConst a, boolConst b) of
          (Just va, Just vb)
            | isTrue va || isTrue vb -> [constExpr (vBool True)]
            | isNull va || isNull vb -> [constExpr (nullOf tBool)]
            | otherwise -> [constExpr (vBool False)]
          (Just va, _) | isTrue va -> [constExpr (vBool True)]
          (Just va, _) | isFalse va -> [b]
          (_, Just vb) | isFalse vb -> [a]
          _ -> [a, b]
        step acc c = case acc of
          [one] -> orPair one c
          _ -> case boolConst c of
            Just v | isFalse v -> acc
            _ -> acc ++ [c]
    -- an element after a prefix that folded to TRUE is resolved but its columns are not read, as an
    -- OR chain's dropped right operand (planner.md §3.7: the touched-set walk sees the folded tree)
    folding <- readIORef (rFold r)
    let decidedTrue acc = case acc of
          [one] | Just v <- boolConst one -> isTrue v
          _ -> False
        resolveItems acc [] = pure (reverse acc)
        resolveItems acc (c : cs) = do
          before <- readIORef (rTouched r)
          x <- binary r "=" s c False
          let prefix = foldl step [head (reverse acc)] (drop 1 (reverse acc))
          when (not (null acc) && decidedTrue prefix && folding) $ writeIORef (rTouched r) before
          resolveItems (x : acc) cs
    comps0 <- resolveItems [] vs
    let comps = case comps0 of
          (c0 : rest) -> foldl step [c0] rest
          [] -> []
    let e =
          mkExpr tBool $ \m -> do
            mapM_ (\_ -> operation m) (drop 1 comps)
            let go unknown [] = pure (if unknown then nullOf tBool else vBool False)
                go unknown (c : cs) = do
                  v <- exRun c m
                  if isNull v then go True cs else if boolOf v then pure (vBool True) else go unknown cs
            go False comps
    let subj = case comps of
          (c : _) | NCompare _ x _ <- exNode c -> x
          _ -> constExpr (nullOf tUnknown)
        e' = case comps of
          [one] | length comps0 > 1 -> one
          _ -> e {exNode = NIn subj comps}
    if neg then negateBool r e' else pure e'
  In s _ (Just q) neg -> hkMembership (rHooks r) r s q neg
  Call f
    | fName f == "merge_action" -> do
        res <- hkCall (rHooks r) r f
        maybe (throwIO (syntaxError "MERGE_ACTION() can only be used in the RETURNING list of a MERGE command")) pure res
    | otherwise -> callExpr r f
  Conditional input arms otherwise' -> conditional r input arms otherwise' context
  Default -> throwIO (syntaxError "DEFAULT is not allowed in this context")
  NamedArg _ _ -> throwIO (syntaxError "named argument is not allowed here")
  Star _ -> throwIO (syntaxError "\"*\" is not allowed here")
  _ -> throwIO (featureNotSupported "expression is not implemented yet")

joinDots :: [String] -> String
joinDots [] = ""
joinDots [x] = x
joinDots (x : xs) = x ++ "." ++ joinDots xs

literal :: Resolver -> LitKind -> String -> Maybe SqlType -> IO Expression
literal r k text context = case k of
  LInteger -> do
    n <- throwR (parseIntegerLiteral text)
    case context of
      Just t | isInteger t -> constExpr <$> throwR (valueOfInteger t n)
      Just t | tKind t == KDecimal -> pure (constExpr (vDec (decFromInteger n)))
      Just t | isFloat t -> constExpr <$> throwR (valueOfFloat t (if tKind t == KF32 then realToFrac (fromRational (toRational n) :: Float) else fromRational (toRational n)))
      _ | n == 9223372036854775808 -> pure (constExpr (vDec (decFromInteger n)))
        | otherwise -> constExpr <$> throwR (valueOfInteger (if n >= -2147483648 && n <= 2147483647 then tI32 else tI64) n)
  LDecimal -> do
    d <- throwR (decParse text)
    case context of
      Just t | isFloat t -> constExpr <$> castValue Nothing (vDec d) t
      _ -> pure (constExpr (vDec d))
  LString -> case context of
    -- an untyped string literal in a host-type context reads through the type's input (host-types.md §5.1)
    Just t | isHost t -> case hostInput t text of
      Right hv -> pure (constExpr hv)
      Left (c, msg) -> throwIO (sqlError c msg)
    Just t | tKind t == KDate && isClockDate text -> pure (dateLiteralExpr text)
    Just t | tKind t `elem` [KBytea, KUuid, KDate, KTimestamp, KTimestamptz, KTime, KInterval, KJson, KJsonb, KJsonpath, KArray, KRange, KComposite, KEnum] ->
      constExpr <$> literalValue (rMeter r) text t
    -- a literal beside a bpchar adapts to the unbounded bpchar (bpchar.md §5)
    Just t | tKind t == KBpchar -> pure (constExpr (Value tBpchar (DText text)))
    _ -> pure (constExpr (vText text))
  LWord -> pure . constExpr $ case text of
    "null" -> nullOf (fromMaybe tUnknown context)
    _ -> vBool (text == "true")

-- | 'today' / 'now' / … read the statement clock in the session zone, per evaluation.
dateLiteralExpr :: String -> Expression
dateLiteralExpr text = mkExpr tDate $ \m -> do
  operation m
  castValue (Just m) (vText text) tDate

-- | The type an occurrence earlier in resolution order gave `$N` (functions.md §9.1): a SELECT's
-- clauses count in the spec's order (FROM, GROUP BY, select list, HAVING, WHERE, ORDER BY), not the
-- order this core resolves them in.
paramFixedType :: Resolver -> Int -> IO (Maybe SqlType)
paramFixedType r i = case rMeter r of
  Nothing -> pure Nothing
  Just m -> do
    fx <- MS.lookup i <$> readIORef (mParamFixed m)
    cur <- readIORef (mParamClause m)
    pure $ case fx of
      Just (rank, t) | maybe True (rank <=) cur -> Just t
      _ -> Nothing

-- | Resolve within a SELECT clause of the given rank (top level only: a nested query's clauses
-- belong to the clause that holds it).
inParamClause :: Resolver -> Int -> IO a -> IO a
inParamClause r rank act = case rMeter r of
  Nothing -> act
  Just m -> do
    cur <- readIORef (mParamClause m)
    case cur of
      Just _ -> act
      Nothing -> (writeIORef (mParamClause m) (Just rank) >> act) `finally` writeIORef (mParamClause m) Nothing

-- | A function argument: a `$N` an earlier occurrence typed takes that type (functions.md §9.1).
resolveArg :: Resolver -> Expr -> IO Expression
resolveArg r a = do
  memo <- readIORef (rArgMemo r)
  writeIORef (rArgMemo r) Nothing
  case memo of
    Just (k, e) | k == a -> pure e
    _ -> resolveArg' r a

resolveArg' :: Resolver -> Expr -> IO Expression
resolveArg' r a = case unwrap a of
  Param i -> do
    fixed <- paramFixedType r i
    resolve r a fixed
  _ -> resolve r a Nothing

parameter :: Resolver -> Int -> Maybe SqlType -> IO Expression
parameter r i context = do
  let typed = maybe False ((/= KUnknown) . tKind) context
  forM_ (rMeter r) $ \m -> modifyIORef' (mParamUse m) (MS.insertWith (\_ (u, f) -> (u + 1, f)) i (1, 0))
  forM_ (rMeter r) $ \m -> forM_ context $ \t -> when (tKind t `notElem` [KUnknown, KRecord]) $
    readIORef (mParamClause m) >>= \c -> modifyIORef' (mParamFixed m) (MS.insertWith (\_ old -> old) i (fromMaybe 0 c, t))
  parameter' r i context typed

parameter' :: Resolver -> Int -> Maybe SqlType -> Bool -> IO Expression
parameter' r i context typed
  | i > length (rArgs r) =
      if rExplainProbe r
        then pure (mkConst (fromMaybe tUnknown context) (\_ -> throwIO (sqlError "42P02" ("there is no parameter $" ++ show i))))
        else do
          -- no value: evaluation reports 42P18 when some parameter is untyped, else the count
          -- mismatch (42601); the statement's end check catches an unevaluated one
          let _ = typed
              n = length (rArgs r)
          pure (mkConst (fromMaybe tUnknown context) (\m -> paramCheck m True n >> throwIO (sqlError "42601" ("there is no value for parameter $" ++ show i)))) {exNode = NParam i (nullOf (fromMaybe tUnknown context))}
  | tKind (vType (rArgs r !! (i - 1))) == KUnknown && isNull (rArgs r !! (i - 1)) && rExplainProbe r = do
      -- an unbound probe parameter (plain EXPLAIN without values): typed by context, value unknown
      let t = fromMaybe tUnknown context
      pure (mkConst t (\_ -> throwIO (sqlError "42P02" ("there is no parameter $" ++ show i)))) {exNode = NParam i (rArgs r !! (i - 1))}
  | otherwise = do
      let v0 = rArgs r !! (i - 1)
      v <- case context of
        -- EXPLAIN's probe padding stays unbound (its value unknown to the planner)
        Just _ | isUnboundParam v0 -> pure v0
        -- an integer context records its width; a value too wide for this occurrence keeps its
        -- own width here (a widened comparison), and the statement end checks the widest (api.md §5)
        Just t | isInteger t && isInteger (vType v0) ->
          if isNull v0
            then pure (nullOf t)
            else do
              let n = toInteger (intOf v0)
                  bits ty = case tKind ty of
                    KI16 -> 16
                    KI32 -> 32
                    _ -> 64
                  need
                    | n >= -32768 && n <= 32767 = 16
                    | n >= -2147483648 && n <= 2147483647 = 32
                    | otherwise = 64
              forM_ (rMeter r) $ \m -> recordParamWidth m i (bits t) need
              case valueOfInteger t n of
                Right v -> pure v
                Left _ -> throwR (valueOfInteger tI64 n)
        Just t | tKind t == KInterval && tKind (vType v0) == KText -> castValue Nothing v0 t
        Just t | tKind t == KBytea && tKind (vType v0) == KText -> castValue Nothing v0 t
        Just t | tKind t == KJsonpath && tKind (vType v0) == KText -> castValue Nothing v0 t
        -- A text instant without an offset uses the resolving session's
        -- zone at binding, just as a literal of the same type does.
        Just t | tKind t == KTimestamptz, DText s <- vDatum v0 -> literalValue (rMeter r) s t
        -- a text-form value binds through the context type's input function
        Just t | tKind (vType v0) == KText && tKind t `elem` [KUuid, KDate, KTimestamp, KTime, KInterval, KBool, KDecimal, KF32, KF64, KJsonb, KJson, KEnum] && not (isNull v0) -> castValue Nothing v0 t
        Just t | tKind t == KEnum && isNull v0 && tKind (vType v0) `elem` [KText, KUnknown] -> pure (nullOf t)
        -- a host-typed slot binds a text value through the type's input (host-types.md §6.2)
        Just t | isHost t && tKind (vType v0) `elem` [KText, KUnknown] -> if isNull v0 then pure (nullOf t) else castValue Nothing v0 t
        -- an integer or decimal value binds into a float slot (float.md §4)
        Just t | isFloat t && (isInteger (vType v0) || tKind (vType v0) == KDecimal) -> castValue Nothing v0 t
        Just t | isNull v0 && tKind (vType v0) == KUnknown -> pure (nullOf t)
        -- a text-form array parameter binds as the array its context expects
        Just t | tKind t == KArray && tKind (vType v0) `elem` [KText, KUnknown] && not (isNull v0) -> castValue Nothing v0 t
        -- A text value cannot bind an integer slot, or vice versa (api.md §5).
        Just t | isInteger t && tKind (vType v0) == KText && not (isNull v0) ->
          throwIO (typeMismatch ("parameter $" ++ show i ++ " of type text does not match type " ++ typeName t))
        Just t | tKind t == KText && tKind (vType v0) `notElem` [KText, KUnknown] && not (isNull v0) ->
          throwIO (typeMismatch ("parameter $" ++ show i ++ " of type " ++ typeName (vType v0) ++ " does not match type text"))
        -- a container parameter binds the matching host value or its text form (api.md §5)
        Just t | tKind t `elem` [KArray, KComposite, KRange] -> bindContainer t v0
        _ -> pure v0
      -- evaluation first checks that every parameter got a type (no partial work after a 42P18)
      let ty = case context of
            Just t | isUnboundParam v -> t
            _ -> vType v
      pure (mkConst ty (\m -> paramIndexCheck m i >> pure v)) {exNode = NParam i v}

-- | A container parameter's value (api.md §5): a host array has each element coerced to the
-- element type keeping its shape, a host composite must match the field count and has each field
-- coerced, a text value reads through the type's input; anything else is 42804.
bindContainer :: SqlType -> Value -> IO Value
bindContainer t v
  | isNull v = pure (nullOf t)
  | tKind (vType v) `elem` [KText, KUnknown] = literalValue Nothing (textOf v) t
  | otherwise = element t v
  where
    wrong = throwIO (typeMismatch ("parameter value of type " ++ typeName (vType v) ++ " does not match type " ++ typeName t))
    element ty x
      | isNull x = pure (nullOf ty)
      | tKind ty == KArray = case vDatum x of
          DArray a -> do
            es <- mapM (element (fromMaybe tUnknown (tElement ty))) (arrElems a)
            pure (vArray ty a {arrElems = es})
          _ -> wrong
      | tKind ty == KComposite = case vDatum x of
          DRow fs | length fs == length (tFields ty) -> vRow ty <$> zipWithM (\f y -> element (fieldType f) y) (tFields ty) fs
          _ -> wrong
      | isInteger ty && isInteger (vType x) = throwR (valueOfInteger ty (toInteger (intOf x)))
      | tKind ty == KDecimal && isInteger (vType x) = castValue Nothing x ty
      | isFloat ty && (isInteger (vType x) || tKind (vType x) == KDecimal) = castValue Nothing x ty
      | tKind ty == tKind (vType x) && tKind ty `notElem` [KArray, KComposite, KRange, KRecord] = castValue Nothing x ty
      | otherwise = wrong

-- | Column lookup with qualifier rules, ambiguity, LATERAL forbidding and outer correlation.
lookupName :: Resolver -> [Name] -> IO (Maybe Expression)
lookupName r parts = do
  c <- lookup' r parts False
  case c of
    Just _ -> pure c
    Nothing -> if length parts /= 1 then pure Nothing else lookup' r parts True

lookup' :: Resolver -> [Name] -> Bool -> IO (Maybe Expression)
lookup' r parts wholeRow
  -- `*` expansion's positional reference to one of several same-named columns
  | ["$slot", k] <- parts, [(i, "")] <- reads k, i < length (rBindings r), Just gi <- bGen (rBindings r !! i), virtualLaidOut r i gi =
      Just <$> expandVirtual r i (rBindings r !! i) gi
  | ["$slot", k] <- parts, [(i, "")] <- reads k, i < length (rBindings r) = do
      let b = rBindings r !! i
      markTouched r i
      pure (Just (Expression (bType b) (\_ -> readSlot (rFrame r) i) False (bColl b) Nothing (NColumn i) Nothing (bStats b) Nothing))
  | (length parts == 1 && (head parts `elem` rExcludedNames r || Just (head parts) == rExcludedAlias r))
      || (length parts > 1 && Just (parts !! (length parts - 2)) == rExcludedAlias r) =
      pure Nothing
  | otherwise = do
      let bs = zip [0 :: Int ..] (rBindings r)
          prefix = init parts
          lastName = last parts
      whole <-
        if wholeRow
          then do
            let cands = [(i, b) | (i, b) <- bs, bWholeAllowed b, bQualifier b == parts]
            case [i | (i, b) <- cands, bScalarFunction b] of
              (i : _) -> do
                markTouched r i
                let b = rBindings r !! i
                pure (Just (Expression (bType b) (\_ -> readSlot (rFrame r) i) False (bColl b) Nothing (NColumn i) Nothing (bStats b) Nothing))
              [] ->
                if null cands
                  then pure Nothing
                  else do
                    when (rPersisted r) $ throwIO (featureNotSupported "whole-row references are not supported in persisted indexes")
                    let nullable = any (bWholeNullable . snd) cands
                        sentinel = case [i | (i, b) <- cands, bWholeNotNull b] of (s : _) -> Just s; [] -> Nothing
                    when (nullable && isNothing sentinel) $ throwIO (featureNotSupported "a nullable whole-row reference requires a NOT NULL column")
                    mapM_ (markTouched r . fst) cands
                    let ty = tRecord [TField (bWholeName b) (bType b) False | (_, b) <- cands]
                        guardSlot = if nullable then sentinel else Nothing
                    -- a virtual field reads its expansion (generated-columns.md §5.1)
                    readers <- forM cands $ \(i, b) -> case bGen b of
                      Just gi | virtualLaidOut r i gi -> do
                        x <- expandVirtual r i b {bWholeNullable = False} gi
                        pure (\m -> exRun x m)
                      _ -> pure (\_ -> readSlot (rFrame r) i)
                    pure . Just . mkExpr ty $ \m -> do
                      skip <- case guardSlot of
                        Just g -> do
                          operation m
                          operation m
                          v <- readSlot (rFrame r) g
                          pure (isNull v)
                        Nothing -> pure False
                      if skip
                        then pure (nullOf ty)
                        else do
                          operation m
                          vs <- mapM ($ m) readers
                          pure (vRow ty vs)
          else pure Nothing
      case whole of
        Just e -> pure (Just e)
        Nothing -> do
          let qualifierMatches b =
                (null prefix && not (bQualifiedOnly b))
                  || (not (null prefix) && prefix == bQualifier b)
                  || (length prefix == 1 && not (null (bQualifier b)) && head prefix == last (bQualifier b))
              matches = [i | (i, b) <- bs, if wholeRow then bScalarFunction b && bQualifier b == parts else bName b == lastName && qualifierMatches b]
          case matches of
            (_ : _ : _) -> throwIO (sqlError "42702" ("column reference \"" ++ lastName ++ "\" is ambiguous"))
            [i] -> do
              -- a group's relations and the FROM items to its left are one namespace (PostgreSQL):
              -- a bare name in both is ambiguous, or refused when only the outer one is forbidden
              when (null prefix && rSameLevelOuter r) $ forM_ (rOuter r) $ \o -> do
                let others = [j | (j, b) <- zip [0 :: Int ..] (rBindings o), bName b == lastName, not (bQualifiedOnly b)]
                unless (null others) $
                  if all (`IS.member` rForbidden o) others && not (IS.member i (rForbidden r))
                    then throwIO (sqlError "42P10" "invalid reference to FROM-clause entry for table")
                    else throwIO (sqlError "42702" ("column reference \"" ++ lastName ++ "\" is ambiguous"))
              when (IS.member i (rForbidden r)) $ throwIO (sqlError "42P10" "invalid reference to FROM-clause entry for table")
              let b = rBindings r !! i
              -- a virtual generated column reads only the columns its expression reads
              unless (isJust (bGen b) && virtualLaidOut r i (maybe undefined id (bGen b)) && IM.notMember i (rVirtual r)) $ markTouched r i
              case IM.lookup i (rVirtual r) of
                Just act -> Just <$> act
                Nothing | Just gi <- bGen b, virtualLaidOut r i gi -> Just <$> expandVirtual r i b gi
                Nothing -> do
                  forM_ (rMeter r) $ \m -> traceBinding m ("L " ++ show (bQualifier b) ++ " " ++ bName b)
                  pure (Just (Expression (bType b) (\_ -> readSlot (rFrame r) i) False (bColl b) Nothing (NColumn i) Nothing (bStats b) Nothing))
            [] -> do
              when (any (\b -> bName b == lastName && ((null prefix && not (bQualifiedOnly b)) || (not (null prefix) && prefix == bQualifier b))) (rGrouped r)) $
                throwIO (sqlError "42803" ("subquery uses ungrouped column \"" ++ joinDots parts ++ "\" from outer query"))
              let prefixKnown = not (null prefix) && any (\b -> prefix == bQualifier b || (length prefix == 1 && not (null (bQualifier b)) && head prefix == last (bQualifier b))) (rBindings r)
              case rOuter r of
                Just outer | not prefixKnown -> do
                  inh <- lookup' outer parts wholeRow
                  case inh of
                    Just e -> do
                      writeIORef (rOuterReference r) True
                      modifyIORef' (rOuterReads r) (+ 1)
                      rOnCorrelated outer
                      forM_ (rMeter r) $ \m -> traceBinding m "O"
                      pure (Just e {exNode = NOuter e})
                    Nothing -> finish prefixKnown
                _ -> finish prefixKnown
  where
    finish prefixKnown = do
      let prefix = init parts
      when (not (null prefix) && not prefixKnown && isNothing (rOuter r)) $
        throwIO (undefinedTable ("missing FROM-clause entry for table \"" ++ joinDots prefix ++ "\""))
      when (not (null prefix) && not prefixKnown && isJust (rOuter r)) $ do
        -- the qualifier is unknown in every scope
        known <- anyScopeKnows r prefix
        unless known $ throwIO (undefinedTable ("missing FROM-clause entry for table \"" ++ joinDots prefix ++ "\""))
      pure Nothing

-- | A virtual generated column's reference: its generation expression over the same relation
-- instance (the relation's columns by catalog position), coerced to the column's type when the type
-- differs or carries a typmod (generated-columns.md §5.1, §5.2); on a relation an outer join may
-- NULL-extend, guarded unless null-propagating (§5.3).
expandVirtual :: Resolver -> Int -> Binding -> GenInfo -> IO Expression
expandVirtual r i b gi = do
  let base = i - giOrd gi
      slotOf j = ColName ["$slot", show (base + j)]
      table = concat [[(ColName [n], slotOf j), (ColName [giTable gi, n], slotOf j)] | (j, n) <- zip [0 :: Int ..] (giNames gi)]
      body = case giExpr gi of
        Stored _ x -> x
        x -> x
      ex = substitute table body
      ty = giType gi
  src <- resolve r ex (Just ty)
  let needsCoerce = exType src /= ty || withoutModifiers ty /= ty
      coerced
        | not needsCoerce = src
        | otherwise =
            (mkExpr ty $ \m -> do
                operation m
                v <- exRun src m
                case vDatum v of
                  DText str | tKind ty == KBpchar -> Value ty . DText <$> throwR (assignBpchar (tMaxLength ty) str)
                  DText str | tKind ty == KText && tMaxLength ty >= 0 && length str > tMaxLength ty -> do
                    let (keep, rest) = splitAt (tMaxLength ty) str
                    unless (all (== ' ') rest) $ throwIO (sqlError "22001" ("value too long for type character varying(" ++ show (tMaxLength ty) ++ ")"))
                    pure (Value ty (DText keep))
                  -- a host typmod applies here, explicit false (host-types.md §2.5): the node is its call
                  _ -> castValue (Just m) v ty >>= applyTypmods Nothing False ty)
              {exNode = NAdmitted "cast" [src], exColl = bColl b}
  if not (bWholeNullable b) || nullPropagating body
    then pure coerced
    else case giGuard gi of
      Just g -> do
        let gslot = base + g
        markTouched r gslot
        pure
          (mkExpr ty $ \m -> do
              operation m
              operation m
              gv <- readSlot (rFrame r) gslot
              if isNull gv then pure (nullOf ty) else exRun coerced m)
            {exNode = NAdmitted "case" [coerced], exColl = bColl b}
      Nothing ->
        throwIO
          (featureNotSupported ("cannot read virtual generated column \"" ++ bName b ++ "\" of a relation an outer join may NULL-extend"))

-- | The binding's relation lies in the frame as its table's columns, contiguous in catalog order.
virtualLaidOut :: Resolver -> Int -> GenInfo -> Bool
virtualLaidOut r i gi =
  let base = i - giOrd gi
      bs = rBindings r
      n = length (giNames gi)
   in base >= 0 && base + n <= length bs && and [bWholeName (bs !! (base + j)) == nm | (j, nm) <- zip [0 ..] (giNames gi)]

-- | NULL whenever every column it reads is NULL, by the syntactic rule of generated-columns.md §5.3.
nullPropagating :: Expr -> Bool
nullPropagating e = case e of
  ColName _ -> True
  Paren x -> nullPropagating x
  Stored _ x -> nullPropagating x
  Cast x _ -> nullPropagating x
  Unary op x | op `elem` ["-", "+"] -> nullPropagating x
  Binary op x y | op `elem` ["+", "-", "*", "/", "%", "=", "<>", "!=", "<", "<=", ">", ">="] -> nullPropagating x || nullPropagating y
  _ -> False

anyScopeKnows :: Resolver -> [Name] -> IO Bool
anyScopeKnows r prefix = do
  let here = any (\b -> prefix == bQualifier b || (length prefix == 1 && not (null (bQualifier b)) && head prefix == last (bQualifier b))) (rBindings r)
  if here then pure True else maybe (pure False) (`anyScopeKnows` prefix) (rOuter r)

negateBool :: Resolver -> Expression -> IO Expression
negateBool r operand =
  pure
    (mkExpr tBool $ \m -> do
        operation m
        v <- exRun operand m
        pure (if isNull v then v else vBool (not (boolOf v))))
      {exNode = NAdmitted "not" [operand]}
      >>= foldWith r

-- Casts ------------------------------------------------------------------------------------------

castExpr :: Resolver -> Expr -> TypeName -> IO Expression
castExpr r value tn = do
  target0 <- resolveType r tn
  let target = stripDomain target0
  e <- castTo r value target
  -- a cast is the value-level assignment site of a domain (domain.md §4.6)
  plan <- if hasDomain target0 then hkDomainPlan (rHooks r) target0 else pure Nothing
  case plan of
    Nothing -> pure e
    Just check ->
      foldWith r (e {exRun = \m -> exRun e m >>= \v -> check m v >> pure v, exConstant = False, exFolded = Nothing, exNode = NAdmitted "cast" [e]})

castTo :: Resolver -> Expr -> SqlType -> IO Expression
castTo r value target
  | null builtinPairs || isNullLit value = castTo' r value target
  | otherwise = do
      operand <- resolve r value Nothing
      let from = exType operand
          base t = if tKind t == KArray then fromMaybe tUnknown (tElement t) else t
          pairOf c = (withoutModifiers (hcSource c), withoutModifiers (hcTarget c))
      case [c | c <- builtinCasts, pairOf c == (withoutModifiers (base from), withoutModifiers (base target)), (tKind from == KArray) == (tKind target == KArray)] of
        (c : _) -> registeredBuiltinCast r c operand target
        [] -> castTo' r value target
  where
    reg = hostRegistry r
    builtinCasts = [c | c <- hrCasts reg, not (isHost (hcSource c)), not (isHost (hcTarget c))]
    builtinPairs = builtinCasts

-- | A cast a host registered between two built-in types (host-types.md §5.2): a call of its function,
-- then the target's typmod step (one operator_eval); over an array, element by element, one
-- operator_eval and a call per non-NULL element.
registeredBuiltinCast :: Resolver -> HostCast -> Expression -> SqlType -> IO Expression
registeredBuiltinCast r c operand target
  | tKind target == KArray = do
      modifyIORef' (rHostCalls r) (+ 1)
      let f = hcFunc c
          et = fromMaybe tUnknown (tElement target)
      foldWith r (mkExpr target (\m -> do
        operation m
        v <- exRun operand m
        case vDatum v of
          DArray a -> do
            es <- forM (arrElems a) $ \x -> if isNull x then pure (nullOf et) else do
              chargeN m (fromIntegral (hfCost f))
              y <- either (\(cd, msg) -> throwIO (sqlError cd msg)) pure (hfKernel f [x])
              if withoutModifiers et == et then pure y else castValue (Just m) y et
            pure (Value target (DArray a {arrElems = es}))
          _ -> pure (nullOf target))) {exNode = NCall ("host:" ++ hfName f) [operand]}
  | otherwise = do
      e <- hostCall r (hcFunc c) [operand]
      if withoutModifiers target == target
        then pure e
        else foldWith r (mkExpr target (\m -> operation m >> exRun e m >>= \v -> castValue (Just m) v target)) {exNode = NAdmitted "cast" [e], exSpell = Just ("cast(" ++ spell e ++ " as " ++ typeName (withoutModifiers target) ++ ")")}

castTo' :: Resolver -> Expr -> SqlType -> IO Expression
castTo' r value target =
  case value of
    Lit LString t | tKind target == KDate && isClockDate t -> pure (dateLiteralExpr t)
    RowCtor _ | isComposite target -> do
      v <- hkRowCtor (rHooks r) r (case value of RowCtor vs -> vs; _ -> []) (Just target) True
      pure v
    _ -> do
      let needsCtx = case value of ArrayCtor vs Nothing -> tKind target == KArray && arrayNeedsContext vs; _ -> False
          inputContext
            | isInteger target || isNullLit value || needsCtx || (isParamSyntax value && tKind target `elem` [KText, KBytea, KArray, KRange, KComposite, KTimestamptz]) = Just target
            | otherwise = Nothing
      operand <- resolve r value inputContext
      if hasHostTypmod target then hostTypmodCast r value operand target else castFrom r value operand target

-- | A cast to a host type written with a typmod (host-types.md §2.5): the operand converted to the
-- type, then typmod_apply with explicit true, one operator_eval per call. A cast to the typmod the
-- operand already has is the operand.
hostTypmodCast :: Resolver -> Expr -> Expression -> SqlType -> IO Expression
hostTypmodCast r value operand target
  | exType operand == target = pure operand
  | otherwise = do
      let plain = stripHostTypmods target
      e <- if withoutModifiers (exType operand) == withoutModifiers plain then pure operand else castFrom r value operand plain
      foldWith r (mkExpr target (\m -> exRun e m >>= applyTypmods (Just m) True target))
        { exConstant = exConstant e
        , exNode = NAdmitted "cast" [e]
        , exSpell = Just ("cast(" ++ spell operand ++ " as " ++ typeName target ++ ")")
        }

-- | The rest of 'castTo'': the resolved operand to the target.
castFrom :: Resolver -> Expr -> Expression -> SqlType -> IO Expression
castFrom r value operand target =
      if isHost target || isHost (exType operand) then hostCastExpr r value operand target else if isNullLit value
        then do
          let v = nullOf target
          if tKind target `elem` [KArray, KRange, KText, KJsonpath] || isComposite target
            then pure (constExpr v)
            else foldWith r (mkConst target (\m -> operation m >> pure v)) {exNode = NAdmitted "cast" [constExpr (nullOf tUnknown)]}
        else
          -- a parameter already of the target type is a leaf: no cast node (cost.md §3)
          -- text → text with no varchar length is the identity too (types.md §5)
          if (tKind target `elem` [KRange, KArray] || (tKind target == KText && tMaxLength target < 0) || (isParamSyntax value && tKind target `elem` [KText, KBytea, KComposite, KTimestamptz])) && exType operand == target
            then pure operand
            else do
              let from = exType operand
              let enumish t = tKind t == KEnum || maybe False enumish (tElement t)
              when ((tKind from == KRecord && tKind target == KComposite) || (not (castAllowed from target) && (isComposite from || isComposite target || enumish from || enumish target))) $
                throwIO (sqlError "42846" ("cannot cast type " ++ typeName from ++ " to " ++ typeName target))
              unless (castAllowed from target) $ do
                let deferred = (tKind from == KBytea && isInteger target)
                            || (isInteger from && tKind target == KBytea)
                            || (tKind from == KJsonb && (isNumeric target || tKind target == KBool))
                throwIO (sqlError (if deferred then "0A000" else "42846") ("cannot cast type " ++ typeName from ++ " to " ++ typeName target))
              case value of
                Lit LString t -> do
                  parsed <- literalValue (rMeter r) t target
                  if isComposite target then pure (mkConst target (\m -> operation m >> pure parsed)) else pure (constExpr parsed)
                _ -> do
                  let e =
                        mkExpr target $ \m -> do
                          operation m
                          src <- exRun operand m
                          res <- castValue (Just m) src target
                          unless (exConstant operand || isNull res) $
                            if
                              | tKind target == KText && tKind from == KJsonb -> scalarInput m (jsonRenderedBytes (jsonOf src))
                              | tKind target == KText && tKind from == KBytea -> scalarInput m (2 + 2 * fromIntegral (bytesLen src))
                              | tKind target == KText && (tKind from == KArray || isComposite from) ->
                                  scalarInput m (fromIntegral (utf8Length (renderValue (mZone m) src)))
                              | tKind target == KJson && tKind from == KJsonb -> scalarInput m (jsonRenderedBytes (jsonOf src))
                              -- the element-wise bytea[] → text[] cast is a growth kernel (cost.md §3)
                              | fmap tKind (tElement from) == Just KBytea && fmap tKind (tElement target) == Just KText ->
                                  scalarInput m (payload res) >> guard m
                              | otherwise -> pure ()
                          pure res
                  foldWith r e {exNode = if foldCastable target && not (tKind (exType operand) == KArray && tKind target == KText) && not (textToDatetime (exType operand) target) then NAdmitted "cast" [operand] else NLeaf}
  where
    foldCastable t = tKind t /= KArray
    -- text to a datetime type parses the clock-relative specials, so it never folds (planner.md §3.7)
    textToDatetime from to = tKind from `elem` [KText, KUnknown] && tKind to `elem` [KDate, KTimestamp, KTimestamptz, KInterval, KTime]

isParamSyntax :: Expr -> Bool
isParamSyntax e = case e of
  Param _ -> True
  _ -> False

arrayNeedsContext :: [Expr] -> Bool
arrayNeedsContext vs = all (\v -> isNullLit v || case v of ArrayCtor ws Nothing -> arrayNeedsContext ws; _ -> False) vs

bytesLen :: Value -> Int
bytesLen v = case vDatum v of DBytes b -> B.length b; _ -> 0

jsonOf :: Value -> Json
jsonOf v = case vDatum v of DJsonb j -> j; _ -> JNull

-- Unary ------------------------------------------------------------------------------------------

unary :: Resolver -> String -> Expr -> IO Expression
unary r op v
  | "is json:" `isPrefixOf` op = isJsonPredicate r (drop 8 op) v
  | otherwise = unary' r op v

-- | `x IS [NOT] JSON [VALUE|SCALAR|ARRAY|OBJECT] [WITH UNIQUE KEYS]` (json-sql-functions.md §5.2):
-- a text/json/jsonb operand; malformed text is false; never raises; NULL is NULL.
isJsonPredicate :: Resolver -> String -> Expr -> IO Expression
isJsonPredicate r spec v = do
  let (kind, rest1) = break (== ':') spec
      (uniqS, rest2) = break (== ':') (drop 1 rest1)
      negated = drop 1 rest2 == "true"
      uniq = uniqS == "true"
  operand <- resolve r v Nothing
  unless (tKind (exType operand) `elem` [KText, KJson, KJsonb, KUnknown]) $
    throwIO (sqlError "42804" ("cannot use type " ++ typeName (exType operand) ++ " in IS JSON predicate"))
  let kindOk j = case kind of
        "scalar" -> case j of
          JObject _ -> False
          JArray _ -> False
          _ -> True
        "array" -> case j of
          JArray _ -> True
          _ -> False
        "object" -> case j of
          JObject _ -> True
          _ -> False
        _ -> True
      dup j = case j of
        JObject ms -> let ks = map fst ms in hasDup ks || any (dup . snd) ms
        JArray xs -> any dup xs
        _ -> False
      hasDup ks = case ks of
        [] -> False
        (k : more) -> k `elem` more || hasDup more
  pure . mkExpr tBool $ \m -> do
    operation m
    x <- exRun operand m
    pure $ case vDatum x of
      DNull -> nullOf tBool
      DJsonb j -> vBool (kindOk j /= negated)
      _ ->
        let t = case vDatum x of
              DText s -> s
              DJson s -> s
              _ -> ""
            ok = case (if uniq then parseJson True t else parseJson False t) of
              Right j -> kindOk j && not (uniq && dup j)
              Left _ -> False
         in vBool (ok /= negated)

unary' :: Resolver -> String -> Expr -> IO Expression
unary' r op v = do
  when (op == "-" && unknownOperand v) $ throwIO (sqlError "42725" "operator is not unique")
  fam <- hkUnary (rHooks r) r op v
  case fam of
    Just e -> pure e
    Nothing -> do
      -- a bare parameter tested for NULL gets no type from the test
      case v of
        Param i | op `elem` ["is null", "is not null", "is unknown", "is not unknown"] -> forM_ (rMeter r) (`markFreeParam` i)
        _ -> pure ()
      operand <- resolve r v (if op == "not" then Just tBool else Nothing)
      when (op == "not" && exType operand /= tBool) $ throwIO (typeMismatch "argument of NOT must be type boolean")
      let reg = hostRegistry r
          builtInMinus = op == "-" && (isNumeric (exType operand) || tKind (exType operand) == KInterval)
          known = if unknownOperand v then Nothing else Just operand
          fits = [(cost, fn, slot) | (symbol, fn) <- hrPrefixes reg, symbol == op, [slot] <- [hfArgs fn],
                                   Just cost <- [slotCost reg Nothing known slot]]
          best = minimum [cost | (cost, _, _) <- fits]
      case [(fn, slot) | (cost, fn, slot) <- fits, not builtInMinus, cost == best] of
        [(fn, slot)] -> do
          arg <- maybe (resolve r v (Just slot)) (\e -> coerceArg r e slot) known
          e <- hostCall r fn [arg]
          pure (if isJust (exFolded e) then e else e {exSpell = Just ("(" ++ op ++ " " ++ spell arg ++ ")")})
        _ : _ -> throwIO (sqlError "42725" ("operator is not unique: " ++ op))
        [] -> do
          if op == "+" || op == "-"
            then
              if op == "-" && tKind (exType operand) == KInterval
                then hkNegInterval (rHooks r) operand
                else do
                  unless (isNumeric (exType operand)) $ throwIO (undefinedFunction ("operator does not exist: " ++ op ++ " " ++ typeName (exType operand)))
                  let t = exType operand
                      e = mkExpr t $ \m -> do
                        operation m
                        x <- exRun operand m
                        if isNull x || op == "+"
                          then pure x
                          else case vDatum x of
                            DInt n -> if n == minBound then throwIO (overflow (typeName t ++ " out of range")) else throwR (valueOfInteger t (negate (toInteger n)))
                            DFloat f -> pure (Value t (DFloat (negate f)))
                            DDec d -> pure (Value t (DDec (decNegate d)))
                            _ -> pure x
                  foldWith r e {exNode = if op == "-" then NAdmitted "neg" [operand] else NLeaf}
            else do
              let e = mkExpr tBool $ \m -> do
                    operation m
                    x <- exRun operand m
                    pure $ case op of
                      "not" -> if isNull x then x else vBool (not (boolOf x))
                      _
                        | op `elem` ["is null", "is unknown"] -> vBool (if isComposite (vType x) then allNull x else isNull x)
                        | op `elem` ["is not null", "is not unknown"] -> vBool (if isComposite (vType x) then allPresent x else not (isNull x))
                        | op == "is true" -> vBool (not (isNull x) && boolOf x)
                        | op == "is false" -> vBool (not (isNull x) && not (boolOf x))
                        | op == "is not true" -> vBool (isNull x || not (boolOf x))
                        | op == "is not false" -> vBool (isNull x || boolOf x)
                        | otherwise -> nullOf tBool
              when (op `notElem` ["not", "is null", "is unknown", "is not null", "is not unknown", "is true", "is false", "is not true", "is not false"]) $
                throwIO (if op == "variadic" then undefinedFunction "function does not exist for a VARIADIC argument" else undefinedFunction ("operator does not exist: " ++ op ++ " " ++ typeName (exType operand)))
              foldWith r e {exNode = NAdmitted (if op == "not" then "not" else if "null" `isSuffix` op then (if "not" `isPrefixOf` drop 3 op then "isnotnull" else "isnull") else "isbool") [operand]}
  where
    isSuffix a b = reverse a `isPrefixOf` reverse b
    allNull x = isNull x || all isNull (rowOf x)
    allPresent x = not (isNull x) && not (any isNull (rowOf x))

-- Binary -----------------------------------------------------------------------------------------

-- | A filter context's top-level AND chain: conjuncts are cost-ordered (uncorrelated first, then
-- by node count) and evaluation stops at the first non-TRUE conjunct (cost.md §3).
filterPredicate :: Resolver -> Expr -> IO Expression
filterPredicate r syntax = case syntax of
  Binary "and" _ _ -> binary r "and" (leftOf syntax) (rightOf syntax) True
  Between s lo hi False -> binary r "and" (Binary ">=" s lo) (Binary "<=" s hi) True
  _ -> resolve r syntax (Just tBool)
  where
    leftOf (Binary _ a _) = a
    leftOf e = e
    rightOf (Binary _ _ b) = b
    rightOf e = e

predicate :: Resolver -> Expr -> IO Expression
predicate = filterPredicate

writtenPredicate :: Resolver -> Expr -> IO Expression
writtenPredicate r syntax = case syntax of
  Binary "and" a b -> do
    l <- writtenPredicate r a
    rr <- writtenPredicate r b
    when (exType l /= tBool || exType rr /= tBool) $ throwIO (typeMismatch "argument of AND must be type boolean")
    pure . mkExpr tBool $ \m -> do
      operation m
      v <- exRun l m
      if isNull v || not (boolOf v) then pure v else exRun rr m
  _ -> resolve r syntax (Just tBool)

binary :: Resolver -> String -> Expr -> Expr -> Bool -> IO Expression
binary r op a0 b0 filterCtx
  | filterCtx && op == "and" = do
      -- a positive BETWEEN on the AND spine is its two comparisons, two conjuncts each keyed on its
      -- own (planner.md §3.0, grammar.md §21); NOT BETWEEN stays one
      let splitBetween s = case s of
            Binary "and" x y -> Binary "and" (splitBetween x) (splitBetween y)
            Between v lo hi False -> Binary "and" (Binary ">=" v lo) (Binary "<=" v hi)
            _ -> s
          a = splitBetween a0
          b = splitBetween b0
          terms0 = conjuncts (Binary "and" a b)
      -- a constant left conjunct that decides the chain drops the rest, and with it the
      -- uncorrelated subqueries it would never reach (planner.md §3.7)
      -- 0: every conjunct so far folded TRUE; 1: one folded FALSE/NULL (the rest is dropped);
      -- 2: a non-constant conjunct was seen (nothing after it is decided by a constant)
      stateRef <- newIORef (0 :: Int)
      exprs0 <- forM terms0 $ \t -> do
        st <- readIORef stateRef
        undo <- hkInitMark (rHooks r)
        e <- filterPredicate r t
        when (exType e /= tBool) $ throwIO (typeMismatch "argument of AND must be type boolean")
        case st of
          1 -> undo
          2 -> pure ()
          _ -> case exFolded e of
            Just v | isNull v || (tKind (vType v) == KBool && not (boolOf v)) -> writeIORef stateRef 1
            Just v | tKind (vType v) == KBool && boolOf v -> pure ()
            _ -> writeIORef stateRef 2
        pure e
      let foldedTrue e = case exFolded e of
            Just v -> not (isNull v) && tKind (vType v) == KBool && boolOf v
            Nothing -> False
          kept = [(t, e) | (t, e) <- zip terms0 exprs0, not (foldedTrue e)]
          dropped = length kept /= length terms0
          terms = map fst kept
          exprs = map snd kept
      -- folded constant TRUE conjuncts are dropped and FALSE ones decide (planner.md §3.7), then
      -- the chain is cost-ordered (planner.md §3.0)
      keys <- forM (zip3 [0 :: Int ..] terms exprs) $ \(i, t, e) -> do
        let corr = exprCorrelated e
        n <- case exFolded e of
          Just _ -> pure 0
          Nothing -> exprNodesIO r (virtualSyntax r t)
        pure ((if corr then 1 else 0 :: Int, n), i)
      let order = map snd (sortBy (comparing fst) keys)
          changed = order /= [0 .. length terms - 1]
      let tagged = [x {exSyntax = Just t} | (t, x) <- zip terms exprs]
      if null exprs then pure (constExpr (vBool True)) else if length exprs == 1 then pure (head tagged) else if changed || dropped
        then
          pure . (\x -> x {exNode = NChain [tagged !! i | i <- order]}) . mkExpr tBool $ \m -> do
            chargeN m (fromIntegral (length exprs - 1) * costOperatorEval)
            let go [] = pure (vBool True)
                go (i : is) = do
                  v <- exRun (exprs !! i) m
                  if isNull v || not (boolOf v) then pure v else go is
            go order
        -- an unchanged chain keeps its written spine, a BETWEEN's two comparisons nested as written
        -- (EXPLAIN VERBOSE prints that tree, planner.md §3.0)
        else (\x -> x {exNode = NChain tagged, exSpell = Just (spell x)}) <$> filterWritten r (Binary "and" a b) exprs
  | otherwise = binaryWritten r op a0 b0 filterCtx

-- | Rebuild the written left-deep AND spine over already-resolved conjuncts.
filterWritten :: Resolver -> Expr -> [Expression] -> IO Expression
filterWritten r syntax exprs = do
  ref <- newIORef exprs
  let build s = case s of
        Binary "and" x y -> do
          l <- build x
          rr <- build y
          foldConnectiveFilter l rr
        _ -> do
          es <- readIORef ref
          writeIORef ref (drop 1 es)
          pure (head es)
  build syntax
  where
    foldConnectiveFilter l rr = do
      let e = mkExpr tBool $ \m -> do
            operation m
            v <- exRun l m
            if isNull v || not (boolOf v) then pure v else exRun rr m
      foldWith r e {exNode = NAnd l rr}

binaryWritten :: Resolver -> String -> Expr -> Expr -> Bool -> IO Expression
binaryWritten r op a b filterCtx
  | not (null (hostOpsFor (hostRegistry r) op)) = do
      -- the built-in resolution runs first; its error stands when no host operator matches
      -- (extensibility.md §4.2.2, host-types.md §6)
      undo <- hkInitMark (rHooks r)
      res <- try (binaryBuiltin r op a b filterCtx)
      case res of
        Right e -> pure e
        Left (err :: SqlError) -> do
          undo
          h <- hostOperator r op a b
          maybe (throwIO err) pure h
  | otherwise = binaryBuiltin r op a b filterCtx

-- | A host operator (host-types.md §6.2): an unknown operand first assumes the other's type; else
-- every registration it fits, the cheapest winning, ties narrowed by category; two unknown operands
-- of a symbol with built-in operators are 42725.
hostOperator :: Resolver -> String -> Expr -> Expr -> IO (Maybe Expression)
hostOperator r op a b = do
  let reg = hostRegistry r
      unknownArg x = isBareString x || isNullLit x || case unwrap x of
        Param _ -> True
        _ -> False
  ta <- if unknownArg a then pure Nothing else Just <$> resolve r a Nothing
  tb <- if unknownArg b then pure Nothing else Just <$> resolve r b Nothing
  let predicate = op `elem` ["~", "~~"]
      cands = if predicate && not (any (maybe False (isHost . exType)) [ta, tb]) then [] else hostOpsFor reg op
      ambiguous = throwIO (sqlError "42725" ("operator is not unique: " ++ maybe "unknown" (typeName . exType) ta ++ " " ++ op ++ " " ++ maybe "unknown" (typeName . exType) tb))
      same t = [c | c <- cands, withoutModifiers (hoLeft c) == withoutModifiers t, withoutModifiers (hoRight c) == withoutModifiers t]
      fits = [(ca + cb, c) | c <- cands, Just ca <- [slotCost reg Nothing ta (hoLeft c)], Just cb <- [slotCost reg Nothing tb (hoRight c)], not ((isNothing ta || isNothing tb) && ca + cb > 0)]
      builtinSymbols = ["+", "-", "*", "/", "%", "^", "||", "@>", "<@", "&&", "<<", ">>", "&<", "&>", "-|-", "->", "->>", "#>", "#>>", "?", "?|", "?&", "#-", "@?", "@@"]
  pick <- case (ta, tb) of
    (Nothing, Nothing)
      | op `elem` builtinSymbols -> ambiguous
      | otherwise -> pure (narrowOps [0, 1] (map snd fits))
    (Just x, Nothing) | (c : _) <- same (exType x) -> pure [c]
    (Nothing, Just y) | (c : _) <- same (exType y) -> pure [c]
    _ -> case fits of
      [] -> pure []
      _ -> do
        let best = minimum (map fst fits)
            tied = [c | (k, c) <- fits, k == best]
        pure (if length tied == 1 then tied else narrowOps [i | (i, Nothing) <- zip [0 ..] [ta, tb]] tied)
  case pick of
    [] -> if null fits then pure Nothing else ambiguous
    [c] -> do
      x <- maybe (resolve r a (Just (hoLeft c))) (\e -> coerceArg r e (hoLeft c)) ta
      y <- maybe (resolve r b (Just (hoRight c))) (\e -> coerceArg r e (hoRight c)) tb
      e <- hostCall r (hoFunc c) [x, y]
      -- A host operator keeps its infix spelling in EXPLAIN.
      pure (Just (if isJust (exFolded e) then e else e {exSpell = Just (spellBinary op x y)}))
    _ -> ambiguous
  where
    narrowOps ps cs = let fs = narrowByCategory ps [(hoFunc c) {hfArgs = [hoLeft c, hoRight c]} | c <- cs] in [c | c <- cs, any (\f -> hfArgs f == [hoLeft c, hoRight c]) fs]

unknownOperand :: Expr -> Bool
unknownOperand e = isNullLit e || isBareString e || case unwrap e of
  Param _ -> True
  _ -> False

-- An integer constant has its own width under an operator. A numeric
-- constant beside a float reaches the float8 operator (types.md §6).
operatorContext :: Expr -> SqlType -> Maybe SqlType
operatorContext syn sibling
  | isIntegerLit syn && isInteger sibling = Nothing
  | isNumericLit syn && isFloat sibling = Just tF64
  | otherwise = Just sibling

binaryBuiltin :: Resolver -> String -> Expr -> Expr -> Bool -> IO Expression
binaryBuiltin r op a b filterCtx = do
  -- Reject an unbound symbol before coercing an unknown string to its neighbour.
  when (operatorSymbol op && op `notElem`
      ["=", "<>", "!=", "<", ">", "<=", ">=", "+", "-", "*", "/", "%", "^", "||", "@>", "<@", "&&",
       "<<", ">>", "&<", "&>", "-|-", "->", "->>", "#>", "#>>", "?", "?|", "?&", "#-", "@?", "@@",
       "~", "~*", "!~", "!~*", "~~", "~~*", "!~~", "!~~*", "<->"]) $ do
    _ <- resolve r a Nothing
    _ <- resolve r b Nothing
    throwIO (undefinedFunction ("operator does not exist: " ++ op))
  when (op `elem` ["+", "-", "*", "/", "%"] && unknownOperand a && unknownOperand b) $
    throwIO (sqlError "42725" "operator is not unique")
  rowCmp <- case (a, b) of
    (RowCtor _, Subquery _) | op `elem` ["=", "<>", "!=", "<", ">", "<=", ">="] -> Just <$> hkRowComparison (rHooks r) r op a b
    _ -> pure Nothing
  case rowCmp of
    Just e -> pure e
    Nothing -> do
      fam <- if op `elem` ["and", "or"] then pure Nothing else hkBinary (rHooks r) r op a b
      case fam of
        Just e -> foldWith r e
        Nothing
          | op == "and" || op == "or" -> do
              left <- case a of
                Binary "and" x y | filterCtx -> binary r "and" x y True
                _ -> resolve r a (Just tBool)
              undo <- hkInitMark (rHooks r)
              touchedBefore <- readIORef (rTouched r)
              right <- case b of
                Binary "and" x y | filterCtx -> binary r "and" x y True
                _ -> resolve r b (Just tBool)
              -- a constant left operand that decides the connective drops the right operand's
              -- uncorrelated subqueries (planner.md §3.7)
              -- and its columns are not read (explain.md touched set, planner.md §3.7: the touched-set
              -- walk sees the folded tree)
              folding <- readIORef (rFold r)
              let dropRight = undo >> when folding (writeIORef (rTouched r) touchedBefore)
              case exFolded left of
                Just x
                  | tKind (vType x) == KBool && not (isNull x) && boolOf x == (op == "or") -> dropRight
                  | op == "and" && filterCtx && isNull x -> dropRight
                _ -> pure ()
              when (exType left /= tBool || exType right /= tBool) $ throwIO (typeMismatch ("argument of " ++ (if op == "and" then "AND" else "OR") ++ " must be type boolean"))
              let e = mkExpr tBool $ \m -> do
                    operation m
                    x <- exRun left m
                    if op == "and" && ((filterCtx && isNull x) || (not (isNull x) && not (boolOf x)))
                      then pure x
                      else
                        if op == "or" && not (isNull x) && boolOf x
                          then pure x
                          else do
                            y <- exRun right m
                            if not (isNull y) && boolOf y == (op == "or")
                              then pure y
                              else if isNull x || isNull y then pure (nullOf tBool) else pure y
              foldWith r e {exNode = if op == "and" then NAnd left right else NOr left right}
          | otherwise -> operands
  where
    isCompare = op `elem` ["=", "<>", "!=", "<", ">", "<=", ">=", "is distinct from", "is not distinct from"]
    operands = do
      (x0, y0) <-
        if isCompare && (isParam a || isParam b)
          then do
            x <- resolve r a Nothing
            y <- resolve r b Nothing
            -- an integer parameter adopts the other side's integer type (a value outside it is 22003)
            let numericT t = isInteger t || tKind t == KDecimal
                textInput t = tKind t `elem` [KUuid, KDate, KTimestamp, KTimestamptz, KTime, KInterval, KBool, KDecimal, KF32, KF64, KJsonb, KRange, KEnum]
                adopt p other self target = isParam p && not (isParam other) && (isInteger target || (numericT (exType self) && isFloat target) || (tKind (exType self) == KText && textInput target) || tKind target `elem` [KText, KArray, KComposite, KRange])
                -- an anonymous record does not type a parameter (api.md §5)
                untypable p other = isParam p && tKind (exType other) == KRecord
            when (untypable a y || untypable b x) $ throwIO (sqlError "42P18" "could not determine data type of parameter")
            -- two bare integer parameters with no anchoring type default to i64 (api.md §5)
            let bothInt = isParam a && isParam b && isInteger (exType x) && isInteger (exType y)
            x' <- if bothInt then resolve r a (Just tI64) else if isNullLit a || adopt a b x (exType y) then resolve r a (Just (exType y)) else pure x
            y' <- if bothInt then resolve r b (Just tI64) else if isNullLit b || adopt b a y (exType x') then resolve r b (Just (exType x')) else pure y
            pure (x', y')
          else
            if isNullLit a || (isAdaptable a && not (isAdaptable b) && not (isNullLit b))
              then do
                y <- resolve r b Nothing
                let ctx
                      | temporalStringContext a (exType y) = tInterval
                      | isNullLit a && tKind (exType y) == KInterval && op == "*" = tDecimal
                      | op == "||" && isNullLit a && tKind (exType y) `notElem` [KArray, KJsonb, KBytea] = tText
                      | op == "||" && isStrLit a && tKind (exType y) `notElem` [KArray, KJsonb, KBytea] = tText
                      -- `||` declares text beside a non-container operand: a parameter there is text
                      | op == "||" && isParam a && tKind (exType y) `notElem` [KArray, KJsonb, KJson, KBytea, KRange, KComposite] = tText
                      | otherwise = exType y
                x <- resolve r a (operatorContext a ctx)
                pure (x, y)
              else do
                x <- resolve r a Nothing
                let ctx
                      | temporalStringContext b (exType x) = Just tInterval
                      | isNullLit b && tKind (exType x) == KInterval && (op == "*" || op == "/") = Just tDecimal
                      | op == "||" && tKind (exType x) == KArray && isNullLit b = Nothing
                      | op == "||" && isNullLit b && tKind (exType x) `notElem` [KArray, KJsonb, KBytea] = Just tText
                      | op == "||" && isStrLit b && tKind (exType x) `notElem` [KArray, KJsonb, KBytea] = Just tText
                      | op == "||" && isParam b && tKind (exType x) `notElem` [KArray, KJsonb, KJson, KBytea, KRange, KComposite] = Just tText
                      | op == "||" && tKind (exType x) == KArray && isAdaptable b = tElement (exType x)
                      | op == "-" && tKind (exType x) == KJsonb && isAdaptable b = if isIntegerLit b then Nothing else Just tText
                      | isNullLit b || isAdaptable b = Just (exType x)
                      | otherwise = Nothing
                y <- resolve r b (ctx >>= operatorContext b)
                pure (x, y)
      -- an untyped (NULL-bound) parameter adopts the other operand's type
      (x1, y1) <- case () of
        _
          | isParam a && tKind (exType x0) == KUnknown && tKind (exType y0) `notElem` [KUnknown, KRecord] -> (\x -> (x, y0)) <$> resolve r a (Just (exType y0))
          | isParam b && tKind (exType y0) == KUnknown && tKind (exType x0) `notElem` [KUnknown, KRecord] -> (,) x0 <$> resolve r b (Just (exType x0))
          | otherwise -> pure (x0, y0)
      when (op == "+" && ((isNullLit a && tKind (exType y1) `elem` [KDate, KTime])
                       || (isNullLit b && tKind (exType x1) `elem` [KDate, KTime]))) $
        throwIO (sqlError "42725" "operator is not unique")
      (x, y) <- if op `elem` ["*", "/"] && tKind (exType x1) == KInterval && isNumeric (exType y1)
        then (,) x1 <$> asDouble r y1
        else if op == "*" && tKind (exType y1) == KInterval && isNumeric (exType x1)
          then (\x -> (x, y1)) <$> asDouble r x1
          else floatOperands r x1 y1
      -- `||` over a bpchar operand is text concatenation of the stripped value (bpchar.md §7)
      (x, y) <- pure (if op == "||" then (stripBpchar x, stripBpchar y) else (x, y))
      jsonE <- if op `elem` ["-", "||"] && any (\t -> tKind t `elem` [KJson, KJsonb]) [exType x, exType y] then hkJsonOp (rHooks r) op x y else pure Nothing
      if isJust jsonE then pure (fromMaybe x jsonE) else if isCompare
        then comparison x y
        else
          if op == "||"
            then do
              -- a bare string literal beside an array is `unknown` and reads as the array (types.md §5)
              let strLit e = case e of
                    Lit LString _ -> True
                    _ -> False
              -- an integer literal (or a constructor of them) adopts the other side's integer element type
              -- (only when the value fits it; a wider literal widens the result instead)
              let litValue e = case e of
                    Lit LInteger t -> case reads t :: [(Integer, String)] of
                      [(n, "")] -> Just n
                      _ -> Nothing
                    Unary "-" q -> negate <$> litValue q
                    Paren q -> litValue q
                    _ -> Nothing
                  fits t e = case (litValue e, fmap tKind (tElement t)) of
                    (Just n, Just KI16) -> n >= -32768 && n <= 32767
                    (Just n, Just KI32) -> n >= -2147483648 && n <= 2147483647
                    (Just n, Just KI64) -> n >= -9223372036854775808 && n <= 9223372036854775807
                    _ -> False
                  intCtor t e = case e of
                    ArrayCtor es Nothing -> not (null es) && all (\q -> fits t q || isNullLit q) es && any (fits t) es
                    _ -> False
                  intElem t = tKind t == KArray && maybe False isInteger (tElement t)
                  adaptTo syn other cur
                    | strLit syn && tKind other == KArray = resolve r syn (Just other)
                    | intElem other && intCtor other syn = resolve r syn (Just other)
                    | intElem other && fits other syn = resolve r syn (tElement other)
                    | otherwise = pure cur
              x <- adaptTo a (exType y) x
              y <- adaptTo b (exType x) y
              arr <- if tKind (exType x) == KArray || tKind (exType y) == KArray then hkConcat (rHooks r) x y (isNullLit a) (isNullLit b) else pure Nothing
              -- an operator keeps no typmod: a || a over decimal(5,2)[] is decimal[] (array.md §13)
              pure (fmap (\e -> if tKind (exType e) == KArray then e {exType = withoutModifiers (exType e), exRun = \m -> (\v -> if tKind (vType v) == KArray then v {vType = withoutModifiers (vType v)} else v) <$> exRun e m} else e) arr)
                >>= maybe (concatOp x y) pure
                -- the concatenation is one call node over its operands (a GIN operand reads through it)
                >>= \e -> foldWith r (case (exFolded e, exNode e) of (Nothing, NLeaf) -> e {exNode = NCall "||" [x, y]}; _ -> e)
            else do
              t <- hkTemporal (rHooks r) op x y
              case t of
                Just e -> foldWith r e
                Nothing -> arithmetic x y
    isParam (Param _) = True
    isParam _ = False
    isStrLit e = case unwrap e of
      Lit LString _ -> True
      _ -> False
    temporalStringContext s sibling = op == "+" && ((tKind sibling `elem` [KTimestamp, KTimestamptz] && unknownOperand s) || (tKind sibling == KTime && isStrLit s))
    comparison x1 y1 = do
      (x, y) <- hostReconcile r x1 y1
      throwR (compatible (exType x) (exType y))
      coll <- throwR (collComparison (exColl x) (exColl y) >>= collRequire)
      collation <- case rMeter r of
        Just m -> throwR (envCollationM m coll)
        Nothing -> pure Nothing
      let -- IS [NOT] DISTINCT FROM charges no varlen_compare for a bytea body (cost.md §3)
          distinctCompare m0 xv yv = case (vDatum xv, vDatum yv) of
            (DBytes p, DBytes q) -> pure (hostKeyBody (vType xv) p == hostKeyBody (vType yv) q)
            _ -> (== EQ) <$> compareM m0 xv yv
      let e = mkExpr tBool $ \m -> do
            operation m
            xv <- exRun x m
            yv <- exRun y m
            if op == "is distinct from" || op == "is not distinct from"
              then do
                eq <-
                  if isNull xv && isNull yv
                    then pure True
                    else if isNull xv || isNull yv then pure False else distinctCompare m xv yv
                pure (vBool ((op == "is not distinct from") == eq))
              else
                if isNull xv || isNull yv
                  then pure (nullOf tBool)
                  else
                    if isComposite (vType xv)
                      then compositeSqlCompare m op (rowOf xv) (rowOf yv)
                      else do
                        o <- if op `elem` ["=", "!=", "<>"] then compareM m xv yv else collatedCompare m collation xv yv
                        pure . vBool $ case op of
                          "=" -> o == EQ
                          "<" -> o == LT
                          ">" -> o == GT
                          "<=" -> o /= GT
                          ">=" -> o /= LT
                          _ -> o /= EQ
      foldWith r e {exNode = if op `elem` ["is distinct from", "is not distinct from"] then NAdmitted (if op == "is distinct from" then "distinct" else "notdistinct") [x, y] else NCompare (if op == "!=" then "<>" else op) x y}
    concatOp x0 y0 = do
      -- PostgreSQL's anynonarray || text / text || anynonarray: the non-text operand renders
      -- through its ::text cast (string-functions.md §5)
      let isText e = tKind (exType e) `elem` [KText, KUnknown]
          textCast e
            | tKind (exType e) == KUnknown = pure (constExpr (nullOf tText)) {exConstant = True}
            | isText e || tKind (exType e) == KBytea && not (isText x0 || isText y0) = pure e
            | isComposite (exType e) || tKind (exType e) == KRange = throwIO (featureNotSupported ("cannot concatenate " ++ typeName (exType e)))
            | otherwise =
                pure
                  (mkExpr tText $ \m -> do
                      operation m
                      v <- exRun e m
                      if isNull v then pure (nullOf tText) else castValue (Just m) v tText)
                    {exConstant = exConstant e, exSpell = Just ("cast(" ++ spell e ++ " as text)")}
          eitherText = isText x0 || isText y0
      (x, y) <-
        if eitherText && not (tKind (exType x0) == KText && tKind (exType y0) == KText) && tKind (exType x0) /= KArray && tKind (exType y0) /= KArray
          then (,) <$> textCast x0 <*> textCast y0
          else pure (x0, y0)
      let bytes = tKind (exType x) == KBytea && tKind (exType y) == KBytea
      unless (bytes || (tKind (exType x) == KText && tKind (exType y) == KText)) $
        throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " || " ++ typeName (exType y)))
      let rt = if bytes then tBytea else tText
      pure . (\e -> e {exSpell = Just (spellBinary "||" x y)}) . mkExpr rt $ \m -> do
        operation m
        -- `||` is a strict call: both operands are evaluated before a NULL one yields NULL
        -- (functions.md §3)
        xv <- exRun x m
        yv <- exRun y m
        if isNull xv
          then pure (nullOf rt)
          else do
            if isNull yv
              then pure (nullOf rt)
              else do
                let v = case (vDatum xv, vDatum yv) of
                      (DBytes p, DBytes q) -> vBytes (B.append p q)
                      _ -> vText (textOf xv ++ textOf yv)
                unless (exConstant x && exConstant y) $ scalarInput m (payloadBytes v)
                pure v
    arithmetic x y = do
      -- time is a strict island: no implicit time → interval (time.md §9)
      when (any ((== KTime) . tKind) [exType x, exType y]) $
        throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " " ++ op ++ " " ++ typeName (exType y)))
      when (any (\t -> tKind t `elem` [KDate, KTimestamp, KTimestamptz, KInterval]) [exType x, exType y]) $
        throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " " ++ op ++ " " ++ typeName (exType y)))
      -- A missing operator is 42883, including on boolean operands.
      when (any ((== KBool) . tKind) [exType x, exType y]) $
        throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " " ++ op ++ " " ++ typeName (exType y)))
      unless (isNumeric (exType x) && isNumeric (exType y)) $
        throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " " ++ op ++ " " ++ typeName (exType y)))
      rt <- throwR (numericType (exType x) (exType y))
      unless (op `elem` ["+", "-", "*", "/", "%"]) $ throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " " ++ op ++ " " ++ typeName (exType y)))
      let e = mkExpr rt $ \m -> do
            operation m
            xv <- exRun x m
            yv <- exRun y m
            if isNull xv || isNull yv
              then pure (nullOf rt)
              else
                if isInteger rt
                  then throwR (integerOp op (toInteger (intOf xv)) (toInteger (intOf yv)) rt)
                  else
                    if isFloat rt
                      then throwR (floatOp op (floatOf xv) (floatOf yv) rt)
                      else do
                        let dx = decOf xv
                            dy = decOf yv
                        when ((op == "/" || op == "%") && decIsZero dy) $ throwIO divisionByZero
                        decimalWork m op dx dy
                        d <- throwR $ case op of
                          "+" -> decAdd dx dy
                          "-" -> decSub dx dy
                          "*" -> decMul dx dy
                          "/" -> decDiv dx dy
                          _ -> decMod dx dy
                        pure (vDec d)
      -- integer / and % keep their operator: the safe gate proves a literal divisor (planner.md §3.5)
      let kind = if op `elem` ["/", "%"] && isInteger rt then "arith" ++ op else "arith"
      foldWith r e {exNode = NAdmitted kind [x, y], exSpell = Just (spellBinary op x y)}

envCollationM :: Meter -> String -> Result (Maybe Collation)
envCollationM _ "C" = Right Nothing
envCollationM m name = Just <$> envCollation (mEnv m) name

payloadBytes :: Value -> Int64
payloadBytes v = case vDatum v of
  DText t -> fromIntegral (utf8Length t)
  DBytes b -> fromIntegral (B.length b)
  _ -> 0

compareM :: Meter -> Value -> Value -> IO Ordering
compareM m a b = do
  when (incomparable (vType a)) $ throwIO (undefinedFunction ("could not identify a comparison function for type " ++ typeName (vType a)))
  compareValuesM m a b

-- Per-pair float operators widen internally. Only an operand crossing
-- from another numeric family needs a metered cast (float.md §2, §6).
floatOperands :: Resolver -> Expression -> Expression -> IO (Expression, Expression)
floatOperands r x y
  | isFloat tx && isNumeric ty && not (isFloat ty) = (,) x <$> asDouble r y
  | isFloat ty && isNumeric tx && not (isFloat tx) = (\a -> (a, y)) <$> asDouble r x
  | otherwise = pure (x, y)
  where
    tx = exType x
    ty = exType y

asDouble :: Resolver -> Expression -> IO Expression
asDouble r expr = if tKind (exType expr) == KF64 then pure expr else widenFloat r expr

widenFloat :: Resolver -> Expression -> IO Expression
widenFloat r src =
  pure
    (mkExpr tF64 $ \m -> do
        operation m
        v <- exRun src m
        castValue Nothing v tF64)
      {exConstant = exConstant src, exNode = NAdmitted "cast" [src]}
      >>= foldWith r

integerOp :: String -> Integer -> Integer -> SqlType -> Result Value
integerOp op a b t = do
  let (lo64, hi64) = (toInteger (minBound :: Int64), toInteger (maxBound :: Int64))
  v <- case op of
    "+" -> Right (a + b)
    "-" -> Right (a - b)
    "*" -> Right (a * b)
    "/"
      | b == 0 -> Left divisionByZero
      | a == lo64 && b == -1 -> Left (overflow (typeName t ++ " out of range"))
      | otherwise -> Right (a `quot` b)
    "%"
      | b == 0 -> Left divisionByZero
      | b == -1 -> Right 0
      | otherwise -> Right (a `rem` b)
    _ -> Left (featureNotSupported ("integer operator not implemented: " ++ op))
  if v < lo64 || v > hi64 then Left (overflow (typeName t ++ " out of range")) else valueOfInteger t v

floatOp :: String -> Double -> Double -> SqlType -> Result Value
floatOp op a b t = do
  if (op == "/" || op == "%") && b == 0 && not (isNaN a) then Left divisionByZero else pure ()
  let raw = case op of
        "+" -> a + b
        "-" -> a - b
        "*" -> a * b
        "/" -> a / b
        _ -> fmod a b
      res = if tKind t == KF32 then floatNarrow raw else raw
  if isInfinite res && not (isInfinite a) && not (isInfinite b) && not (isNaN a) && not (isNaN b) then Left (overflow "value out of range: overflow") else pure ()
  if res == 0 && a /= 0 && b /= 0 && (op == "*" || (op == "/" && not (isInfinite b))) then Left (overflow "value out of range: underflow") else pure ()
  pure (Value t (DFloat res))
  where
    fmod x y
      | isNaN x || isNaN y || isInfinite x || y == 0 = 0 / 0
      | isInfinite y = x
      | otherwise =
          let q = fromInteger (truncate (x / y)) :: Double
              rr = x - q * y
           in if rr == 0 then (if x < 0 then -0.0 else 0) else rr

numericType :: SqlType -> SqlType -> Result SqlType
numericType a b
  | isInteger a && isInteger b = Right (if tKind a == KI64 || tKind b == KI64 then tI64 else if tKind a == KI32 || tKind b == KI32 then tI32 else tI16)
  | (isInteger a || tKind a == KDecimal) && (isInteger b || tKind b == KDecimal) = Right tDecimal
  | isFloat a && isFloat b = Right (if tKind a == KF64 || tKind b == KF64 then tF64 else tF32)
  | otherwise = Left (typeMismatch ("arithmetic types must be compatible: " ++ typeName a ++ " and " ++ typeName b))

-- | Result-type unification for CASE/COALESCE/set operations (types.md §4).
common :: SqlType -> SqlType -> Result SqlType
common a b
  | tKind a == KUnknown = Right b
  | tKind b == KUnknown = Right a
  | a == b = Right a
  -- two typmods of one host type: the type without one (host-types.md §2.5)
  | isHost a && isHost b && withoutModifiers a == withoutModifiers b = Right (withoutModifiers a)
  | tKind a == KRange || tKind b == KRange = Left (typeMismatch "different range types")
  | isComposite a || isComposite b = compositeCommon a b
  -- a host type among the inputs: PostgreSQL's select_common_type over the implicit casts (host-types.md §5.3)
  | isHost a || isHost b = hostCommon a b
  -- two built-in arrays unify by their element types (types.md §4); element types that do not
  -- unify are 42846 at the input that cannot be converted
  | tKind a == KArray && tKind b == KArray = case common (elemOf a) (elemOf b) of
      Right t -> Right (tArray t)
      Left e
        | errCode e == "42804" && not (isComposite (elemOf a) || isComposite (elemOf b)) ->
            Left (sqlError "42846" ("could not convert type " ++ typeName b ++ " to " ++ typeName a))
        | otherwise -> Left e
  -- bpchar and text cast implicitly both ways: the first input's type wins (bpchar.md §5)
  | tKind a `elem` [KText, KBpchar] && tKind b `elem` [KText, KBpchar] && tKind a /= tKind b = Right (withoutModifiers a)
  | tKind a == tKind b = Right $ case tKind a of
      KText -> tText
      KBpchar -> tBpchar
      KDecimal -> tDecimal
      KTimestamp -> tTimestamp
      KTimestamptz -> tTimestamptz
      KInterval -> tInterval
      _ -> a
  | isFloat a && isNumeric b && not (isFloat b) = Right a
  | isFloat b && isNumeric a && not (isFloat a) = Right b
  | not (isNumeric a && isNumeric b) = Left (typeMismatch ("types " ++ typeName a ++ " and " ++ typeName b ++ " cannot be matched"))
  | otherwise = numericType a b
  where
    elemOf t = fromMaybe tUnknown (tElement t)

hostCommon :: SqlType -> SqlType -> Result SqlType
hostCommon a b
  | category a /= category b = Left (typeMismatch ("types " ++ typeName a ++ " and " ++ typeName b ++ " cannot be matched"))
  | not (preferred a) && reaches a b && not (reaches b a) = Right b
  | reaches b a = Right a
  | otherwise = Left (sqlError "42846" ("could not convert type " ++ typeName b ++ " to " ++ typeName a))
  where
    category t = maybe (if tKind t `elem` [KText, KBpchar] then 'S' else 'X') hiCategory (hostInfo t)
    preferred t = maybe (tKind t == KText) hiPreferred (hostInfo t)
    reaches x y = maybe False (\h -> typeName y `elem` map fst (hiImplicitTo h)) (hostInfo x)

compositeCommon :: SqlType -> SqlType -> Result SqlType
compositeCommon a b
  | a == b = Right a
  | isComposite a && isComposite b && length (tFields a) == length (tFields b) =
      if tKind a == KComposite && tKind b == KComposite
        then Left (typeMismatch "composite types differ")
        else
          if tKind a == KComposite
            then Right a
            else
              if tKind b == KComposite
                then Right b
                else do
                  ts <- zipWithM (\x y -> common (fieldType x) (fieldType y)) (tFields a) (tFields b)
                  Right (tRecord [TField (fieldName x) t False | (x, t) <- zip (tFields a) ts])
  | otherwise = Left (typeMismatch "composite types differ")

compatible :: SqlType -> SqlType -> Result ()
compatible a b
  | incomparable a || incomparable b = Left (undefinedFunction ("operator does not exist: " ++ typeName a ++ " = " ++ typeName b))
  | tKind a == KUnknown || tKind b == KUnknown = Right ()
  -- an enum compares with its own type only (enum.md §6)
  | tKind a == KEnum || tKind b == KEnum = if a == b then Right () else Left (undefinedFunction ("operator does not exist: " ++ typeName a ++ " = " ++ typeName b))
  | tKind a == KRange || tKind b == KRange = if a == b then Right () else Left (undefinedFunction "different range types")
  | isComposite a || isComposite b =
      if isComposite a && isComposite b && length (tFields a) == length (tFields b)
        then mapM_ (\(x, y) -> compatible (fieldType x) (fieldType y)) (zip (tFields a) (tFields b))
        else Left (undefinedFunction ("cannot compare " ++ typeName a ++ " and " ++ typeName b))
  | tKind a == KArray && tKind b == KArray && maybe False incomparable (tElement a) =
      Left (undefinedFunction ("could not identify an equality operator for type " ++ typeName a))
  | tKind a == KArray && tKind b == KArray =
      let ea = fromMaybe tUnknown (tElement a)
          eb = fromMaybe tUnknown (tElement b)
       in if withoutModifiers ea == withoutModifiers eb then Right () else Left (undefinedFunction "incompatible array element types")
  | tKind a == tKind b = Right ()
  -- bpchar × text compares as text, the bpchar side stripped (bpchar.md §5)
  | tKind a `elem` [KText, KBpchar] && tKind b `elem` [KText, KBpchar] = Right ()
  | (isInteger a && isInteger b) || ((isInteger a || tKind a == KDecimal) && (isInteger b || tKind b == KDecimal)) || (isFloat a && isFloat b) = Right ()
  | otherwise = Left (undefinedFunction ("operator does not exist: " ++ typeName a ++ " = " ++ typeName b))

requireComparable :: SqlType -> Result ()
requireComparable t
  | incomparable t = Left (undefinedFunction ("could not identify a comparison function for type " ++ typeName t))
  | tKind t == KArray = requireComparable (fromMaybe tUnknown (tElement t))
  | isComposite t = mapM_ (requireComparable . fieldType) (tFields t)
  | otherwise = Right ()

-- Conditionals -----------------------------------------------------------------------------------

nullIf :: Resolver -> [Expr] -> IO Expression
nullIf r [first, second] = do
  (x0, y0) <-
    if isNullLit first || isAdaptable first
      then do
        y <- resolve r second Nothing
        x <- resolve r first (operatorContext first (if tKind (exType y) == KUnknown then tText else exType y))
        pure (x, y)
      else do
        x <- resolve r first Nothing
        y <- resolve r second (if isNullLit second || isAdaptable second then operatorContext second (exType x) else Nothing)
        pure (x, y)
  (x, y) <- floatOperands r x0 y0
  throwR (compatible (exType x) (exType y))
  throwR (requireComparable (exType x))
  throwR (requireComparable (exType y))
  _ <- throwR (collComparison (exColl x) (exColl y) >>= collRequire)
  let rt
        | isInteger (exType x) && tKind (exType y) == KDecimal = tDecimal
        -- a host pair takes the common type (host-types.md §5.3)
        | isHost (exType x) && isHost (exType y), Right t <- common (exType x) (exType y) = t
        | otherwise = exType x
  -- an admitted node so an index on NULLIF(…) matches it structurally (indexes.md §5.1)
  pure . (\e -> e {exNode = NAdmitted "nullif" [x, y]}) . mkExpr rt $ \m -> do
    operation m
    xv <- exRun x m
    yv <- exRun y m
    eq <- if not (isNull xv) && not (isNull yv) then (== EQ) <$> compareM m xv yv else pure False
    if eq then pure (nullOf rt) else castValue Nothing xv rt
nullIf _ _ = throwIO (syntaxError "NULLIF requires two arguments")

extrema :: Resolver -> String -> [Expr] -> IO Expression
extrema r kind as = do
  args0 <- mapM (\a -> resolve r a Nothing) as
  -- bare string literals take no part in choosing the common type (types.md §5)
  let deferrable a = isBareString a || textParam r a
      others = [exType e | (a, e) <- zip as args0, not (deferrable a), not (isNullLit a)]
  hint <- if any deferrable as && not (null others) then either (const Nothing) Just <$> pure (foldl (\acc t -> acc >>= \x -> common x t) (Right tUnknown) others) else pure Nothing
  args <- forM (zip as args0) $ \(a, e) -> case hint of
    Just h | deferrable a && literalAdapts h -> resolve r a (Just h)
    _ -> pure e
  t0 <- throwR (foldl (\acc e -> acc >>= \t -> common t (exType e)) (Right tUnknown) args)
  let rt = if tKind t0 == KUnknown then tText else t0
  throwR (requireComparable rt)
  coll <- throwR (foldl (\acc e -> acc >>= \c -> collMerge c (exColl e)) (Right collNone) args >>= collRequire)
  collation <- case rMeter r of
    Just m -> throwR (envCollationM m coll)
    Nothing -> pure Nothing
  let e = mkExpr rt $ \m -> do
        operation m
        let go winner [] = pure winner
            go winner (a : rest) = do
              v <- exRun a m
              if isNull v
                then go winner rest
                else do
                  v' <- castValue Nothing v rt
                  if isNull winner
                    then go v' rest
                    else do
                      o <- collatedCompare m collation v' winner
                      go (if (kind == "greatest" && o == GT) || (kind /= "greatest" && o == LT) then v' else winner) rest
        go (nullOf rt) args
  foldWith r e {exNode = NAdmitted "greatest" args}

conditional :: Resolver -> Maybe Expr -> [(Expr, Expr)] -> Expr -> Maybe SqlType -> IO Expression
conditional r input arms otherwise' context = do
  tStart <- readIORef (rTouched r)
  (inp, inpT) <- capture (mapM (\i -> resolve r i Nothing) input)
  armTs <- newIORef []
  (conds, results0, rtype) <- go armTs arms context [] []
  -- CASE considers its ELSE result first (bpchar.md §5): a text arm type does not strip it
  let elseCtx = if rtype == Just tText && not (isNullLit otherwise' || deferrable otherwise') then Nothing else rtype
  (other0, otherT) <- capture (resolve r otherwise' elseCtx)
  armT <- readIORef armTs
  let textPair a b = tKind a `elem` [KText, KBpchar] && tKind b `elem` [KText, KBpchar] && tKind a /= tKind b
  rtype0 <- if isNullLit otherwise' || (deferrable otherwise' && isNothing rtype) then pure rtype else Just <$> maybe (pure (exType other0)) (\t -> throwR (if textPair t (exType other0) then common (exType other0) t else common t (exType other0))) rtype
  let deferred = [res | (_, res) <- arms, deferrable res] ++ [otherwise' | deferrable otherwise']
  rtype' <- case rtype0 of
    Just h | not (null deferred) && not (literalAdapts h) -> Just <$> throwR (common h tText)
    Nothing | not (null deferred) -> pure (Just tText)
    _ -> pure rtype0
  let adaptLit res e = case rtype' of
        Just h | deferrable res && literalAdapts h && exType e /= h -> resolve r res (Just h)
        _ -> pure e
  results <- zipWithM adaptLit (map snd arms) results0
  other <- adaptLit otherwise' other0
  let selected0 = fromMaybe tText rtype'
      selected =
        if isNullLit otherwise'
          then case tKind selected0 of
            KText -> tText
            KDecimal -> tDecimal
            KTimestamp -> tTimestamp
            KTimestamptz -> tTimestamptz
            KInterval -> tInterval
            _ -> selected0
          else selected0
  -- a host arm beside a built-in common type converts through its registered implicit cast, a call
  -- (host-types.md §5.3)
  let hostWrap e
        | isHost (exType e) && not (isHost selected), isJust (hostCastBetween (hostRegistry r) (exType e) selected) = coerceArg r e selected
        | otherwise = pure e
  resultsH <- mapM hostWrap results
  otherH <- hostWrap other
  -- arm pruning (planner.md §3.7): a constant FALSE / NULL condition drops its arm, the first
  -- constant TRUE one ends the CASE as its ELSE; a decimal CASE is left as written
  prune <- (&& tKind selected /= KDecimal) <$> readIORef (rFold r)
  let truth c = case (exFolded c, inp) of
        (Just cv, Nothing) | inFoldDomain cv -> Just (not (isNull cv) && boolOf cv)
        (Just cv, Just i) | Just sv <- exFolded i, inFoldDomain cv, inFoldDomain sv ->
          Just (not (isNull cv) && not (isNull sv) && compareValues sv cv == EQ)
        _ -> Nothing
      pruneArms [] = ([], Nothing)
      pruneArms ((c, res, t) : rest) = case truth c of
        Just False -> pruneArms rest
        Just True -> ([], Just (res, t))
        Nothing -> let (k, tk) = pruneArms rest in ((c, res, t) : k, tk)
      (kept, taken) = if prune then pruneArms (zip3 conds resultsH armT) else (zip3 conds resultsH armT, Nothing)
      other' = maybe otherH fst taken
      conds' = [c | (c, _, _) <- kept]
      results' = [res | (_, res, _) <- kept]
  -- a pruned arm's columns are not read (explain.md touched set)
  when prune $ writeIORef (rTouched r) (IS.unions (tStart : inpT : maybe otherT snd taken : [t | (_, _, t) <- kept]))
  if prune && null kept
    then pure (retype selected other')
    else do
      let e = mkExpr selected $ \m -> do
            operation m
            subject <- mapM (\i -> exRun i m) inp
            let loop [] = exRun other' m >>= \v -> castValue Nothing v selected
                loop ((c, res) : rest) = do
                  cv <- exRun c m
                  case inp of
                    Just i -> do
                      operation m
                      when (tKind (exType i) == KF32 && tKind (exType c) == KF64) (operation m)
                    _ -> pure ()
                  matches <- case subject of
                    Nothing -> pure (not (isNull cv) && boolOf cv)
                    Just s -> if isNull cv || isNull s then pure False else (== EQ) <$> compareM m s cv
                  if matches then exRun res m >>= \v -> castValue Nothing v selected else loop rest
            loop (zip conds' results')
      foldWith r e {exNode = NAdmitted "case" (maybe [] pure inp ++ concat [[c, res] | (c, res) <- zip conds' results'] ++ [other']), exSpell = Just ("(case" ++ maybe "" (\i -> " " ++ spell i) inp ++ concat [" when " ++ spell c ++ " then " ++ spell res | (c, res) <- zip conds' results'] ++ " else " ++ spell other' ++ " end)")}
  where
    deferrable x = isBareString x || textParam r x
    capture act = do
      before <- readIORef (rTouched r)
      writeIORef (rTouched r) IS.empty
      x <- act
      d <- readIORef (rTouched r)
      writeIORef (rTouched r) (IS.union before d)
      pure (x, d)
    go _ [] rt cs rs = pure (reverse cs, reverse rs, rt)
    go armTs ((cond, res) : rest) rt cs rs = do
     ((c, result, rt'), d) <- capture $ do
      c0 <- resolve r cond (Just (maybe tBool (const tUnknown) input))
      c <- case input of
        Nothing -> do
          when (exType c0 /= tBool) $ throwIO (typeMismatch "argument of CASE/WHEN must be type boolean")
          pure c0
        Just i -> do
          ie <- resolve r i Nothing
          cr <- if isNullLit cond || isAdaptable cond then resolve r cond (Just (exType ie)) else pure c0
          _ <- throwR (collComparison (exColl ie) (exColl cr) >>= collRequire)
          throwR (compatible (exType ie) (exType cr))
          if tKind (exType ie) == KF64 && tKind (exType cr) == KF32 then widenFloat r cr else pure cr
      result <- resolve r res rt
      -- a bare string literal ahead of every typed result waits for their type (types.md §5)
      rt' <- if isNullLit res || (deferrable res && isNothing rt) then pure rt else Just <$> maybe (pure (exType result)) (\t -> throwR (common t (exType result))) rt
      pure (c, result, rt')
     modifyIORef armTs (++ [d])
     go armTs rest rt' (c : cs) (result : rs)

-- | The enum support functions (enum.md §6): stable, not strict, never folded.
enumFunction :: Resolver -> FuncCall -> IO Expression
enumFunction r f = do
  args <- mapM (\a -> resolve r a Nothing) (fArgs f)
  let name = fName f
      notEnum = undefinedFunction ("function " ++ name ++ "(" ++ intercalate ", " (map (typeName . exType) args) ++ ") does not exist")
  et <- case (name, args) of
    ("enum_range", [a, b])
      | tKind (exType a) == KEnum && (tKind (exType b) == KEnum || isNullLit (fArgs f !! 1)) && (exType a == exType b || isNullLit (fArgs f !! 1)) -> pure (exType a)
      | tKind (exType b) == KEnum && isNullLit (head (fArgs f)) -> pure (exType b)
      | otherwise -> throwIO notEnum
    (_, [a]) | tKind (exType a) == KEnum -> pure (exType a)
    _ -> throwIO notEnum
  -- the label table is the statement snapshot's (a stable function)
  current <- maybe (pure et) (fmap (fromMaybe et) . hkNamedType (rHooks r)) (tName et)
  let labels = tLabels current
      value (l, k) = Value et (DEnum l k)
      emptyEnum = sqlError "55000" ("enum " ++ typeName et ++ " contains no values")
  args' <- forM args $ \a -> pure (if exType a /= et && tKind (exType a) == KUnknown then a {exType = et} else a)
  pure . (\e -> e {exNode = NAdmitted name args'}) . mkExpr (if name == "enum_range" then tArray et else et) $ \m -> do
    operation m
    vs <- mapM (\a -> exRun a m) args'
    case name of
      "enum_first" -> if null labels then throwIO emptyEnum else pure (value (head labels))
      "enum_last" -> if null labels then throwIO emptyEnum else pure (value (last labels))
      _ -> do
        let keyOf v = case vDatum v of
              DEnum _ k -> Just k
              _ -> Nothing
            (lo, hi) = case vs of
              [a, b] -> (keyOf a, keyOf b)
              _ -> (Nothing, Nothing)
            picked = [lk | lk@(_, k) <- labels, maybe True (<= k) lo, maybe True (k <=) hi]
        pure (Value (tArray et) (DArray (if null picked then arrayEmpty else arrayVector (map value picked))))

-- | A bare string literal: at a common-type site it takes the type the other inputs choose.
isBareString :: Expr -> Bool
isBareString e = case e of
  Lit LString _ -> True
  _ -> False

-- | A text-valued (or untyped NULL) bind parameter: at a common-type site whose other inputs
-- choose an enum, it binds through enum_in (enum.md §2).
textParam :: Resolver -> Expr -> Bool
textParam r e = case e of
  Param i | i <= length (rArgs r) -> tKind (vType (rArgs r !! (i - 1))) `elem` [KText, KUnknown]
  _ -> False

-- | A common type a bare string literal is read as (types.md §5): string-native (category U, D, T),
-- an enum, an array or a range; numbers, boolean and text keep it text.
literalAdapts :: SqlType -> Bool
literalAdapts t = tKind t `elem` [KBpchar, KEnum, KBytea, KUuid, KDate, KTime, KTimestamp, KTimestamptz, KInterval, KJson, KJsonb, KJsonpath, KArray, KRange, KHost]

-- | COALESCE argument pruning (planner.md §3.7): constant NULLs drop, the first non-NULL constant
-- ends the list.
pruneCoalesce :: [Expression] -> [Expression]
pruneCoalesce [] = []
pruneCoalesce (a : rest) = case exFolded a of
  Just v | isNull v -> pruneCoalesce rest
  Just v | inFoldDomain v -> [a]
  _ -> a : pruneCoalesce rest

-- | A pruned CASE / COALESCE's lone operand, still producing the node's type: a free conversion when
-- its own type differs.
retype :: SqlType -> Expression -> Expression
retype t x
  | exType x == t = x
  | otherwise = case exFolded x of
      Just v | isNull v -> constExpr (nullOf t)
      _ -> x {exType = t, exRun = \m -> exRun x m >>= \v -> castValue Nothing v t, exFolded = Nothing, exNode = NLeaf}

-- Calls ------------------------------------------------------------------------------------------

windowArity :: Name -> Int -> Bool
windowArity name n
  | name `elem` ["ntile", "first_value", "last_value"] = n == 1
  | name == "nth_value" = n == 2
  | name `elem` ["lag", "lead"] = n >= 1 && n <= 3
  | otherwise = n == 0

callExpr :: Resolver -> FuncCall -> IO Expression
-- aggregates.md §5: look up the undecorated call first. WITHIN GROUP
-- contributes its ordered arguments, while * contributes none.
callExpr r f | fStar f || fWithinGroup f = do
  let args = fArgs f ++ [oExpr key | fWithinGroup f, key <- fOrder f]
  _ <- callExpr r f {fArgs = args, fStar = False, fWithinGroup = False, fOrder = [], fFilter = Nothing}
  throwIO (sqlError "42809" (fName f ++ " is not an aggregate function"))
callExpr r f = do
  let hostCands = hostFuncsNamed (hostRegistry r) (fName f)
  hosted <- if null hostCands || fStar f || fDistinct f || not (null (fOrder f)) || isJust (fFilter f) then pure Nothing else hostFunction r (fName f) hostCands (fArgs f)
  case hosted of
    Just e -> pure e
    Nothing -> callBuiltin r f

-- | A call that resolves to a host function (host-types.md §6.2, arg-coercion.md §4): candidates of
-- the call's arity whose every slot the argument fills — exactly, by a built-in integer widening, or
-- by a registered implicit cast (cost 10) — the cheapest winning, PostgreSQL's category rule
-- narrowing ties over unknown arguments. Nothing when no candidate takes the arguments.
hostFunction :: Resolver -> String -> [HostFunc] -> [Expr] -> IO (Maybe Expression)
hostFunction r name cands argsSyn = do
  typed <- forM argsSyn $ \a -> if unknownArg a then pure Nothing else Just <$> resolve r a Nothing
  let reg = hostRegistry r
      anyUnknown = any isNothing typed
      -- an unknown argument beside a typed one that needs a coercion does not match (host-types.md §12)
      lits = map literalClass argsSyn
      -- a numeric literal adapting to its slot is no coercion (arg-coercion.md §4 "Adoption")
      coerces cs = or [k > 0 && lit == Nothing | (k, lit) <- zip cs lits]
      fits = [(sum cs, c) | c <- cands, length (hfArgs c) == length argsSyn, Just cs <- [mapM (\(l, te, sl) -> slotCost reg l te sl) (zip3 lits typed (hfArgs c))], not (anyUnknown && coerces cs)]
  case fits of
    [] -> pure Nothing
    _ -> do
      let best = minimum (map fst fits)
          tied = [c | (k, c) <- fits, k == best]
      chosen <- case tied of
        [c] -> pure c
        _ -> case narrowByCategory [i | (i, Nothing) <- zip [0 ..] typed] tied of
          [c] -> pure c
          _ -> throwIO (sqlError "42725" ("function " ++ name ++ "(" ++ intercalate ", " (map (maybe "unknown" (typeName . exType)) typed) ++ ") is not unique"))
      args <- forM (zip3 argsSyn typed (hfArgs chosen)) $ \(a, te, slot) -> case te of
        Nothing -> resolve r a (Just slot)
        Just e -> coerceArg r e slot
      Just <$> hostCall r chosen args
  where
    unknownArg a = isBareString a || isNullLit a || case unwrap a of
      Param _ -> True
      _ -> False
    literalClass a = case unwrap a of
      Lit LInteger _ -> Just "integer_literal"
      Lit LDecimal _ -> Just "decimal_literal"
      _ -> Nothing

-- | Two operands of different host types meet at their common type, each other side converted by
-- its implicit cast (host-types.md §5.3): a cidr column against an inet value compares inet(n).
hostReconcile :: Resolver -> Expression -> Expression -> IO (Expression, Expression)
hostReconcile r x y
  | isHost tx && isHost ty && withoutModifiers tx /= withoutModifiers ty = do
      t <- throwR (common tx ty)
      (,) <$> coerceArg r x t <*> coerceArg r y t
  -- a host type beside another: the one implicit direction registered (host-types.md §5.2)
  | isHost tx || isHost ty =
      let reg = hostRegistry r
          xy = implicitCastReaches reg tx ty
          yx = implicitCastReaches reg ty tx
       in if xy && not yx
            then (\x' -> (x', y)) <$> coerceArg r x ty
            else if yx && not xy then (\y' -> (x, y')) <$> coerceArg r y tx else pure (x, y)
  | otherwise = pure (x, y)
  where
    tx = exType x
    ty = exType y

-- | The cost of an argument in a host slot: 0 exact or unknown, 1 a built-in integer widening, 10 a
-- registered implicit cast (host-types.md §6.2); Nothing when it does not fit.
slotCost :: HostRegistry -> Maybe String -> Maybe Expression -> SqlType -> Maybe Int
slotCost reg lit te slot = case te of
  Nothing -> Just 0
  Just e
    | tKind (exType e) == KUnknown -> Just 0
    | withoutModifiers (exType e) == withoutModifiers slot -> Just 0
    -- the shared arg_coercion rows (arg-coercion.md §3): f32 → f64, a numeric literal into a float
    | not (isInteger (exType e) && isInteger slot), (c : _) <- sort [k | (from, to, k) <- argCoercions, to == kindId (tKind slot), from == kindId (tKind (exType e)) || Just from == lit] -> Just c
    | isInteger (exType e) && isInteger slot && intRank (exType e) <= intRank slot -> Just 1
    -- an integer constant adapts to a narrower integer slot it fits, as a literal does
    | isInteger (exType e) && isInteger slot, Just v <- exFolded e, DInt n <- vDatum v, let (lo, hi) = integerBounds (tKind slot), n >= lo && n <= hi -> Just 1
    | implicitCastReaches reg (exType e) slot -> Just 10
    | otherwise -> Nothing
  where
    intRank t = case tKind t of
      KI16 -> 1 :: Int
      KI32 -> 2
      _ -> 3

-- | PostgreSQL's func_select_candidate over the unknown positions (host-types.md §6.2).
narrowByCategory :: [Int] -> [HostFunc] -> [HostFunc]
narrowByCategory positions cands0 = foldl step cands0 positions
  where
    cat t = maybe (builtinCategory t) hiCategory (hostInfo t)
    pref t = maybe (builtinPreferred t) hiPreferred (hostInfo t)
    step cs i =
      let slots = [hfArgs c !! i | c <- cs]
          cats = map cat slots
          want
            | 'S' `elem` cats = Just 'S'
            | all (== head cats) cats = Just (head cats)
            | otherwise = Nothing
       in case want of
            Nothing -> []
            Just w ->
              let kept = [c | c <- cs, cat (hfArgs c !! i) == w]
                  prefd = [c | c <- kept, pref (hfArgs c !! i)]
               in if null prefd then kept else prefd
    builtinCategory t = case tKind t of
      k | k `elem` [KI16, KI32, KI64, KF32, KF64, KDecimal] -> 'N'
      k | k `elem` [KText, KBpchar] -> 'S'
      KBool -> 'B'
      k | k `elem` [KDate, KTime, KTimestamp, KTimestamptz] -> 'D'
      KInterval -> 'T'
      KArray -> 'A'
      KRange -> 'R'
      KComposite -> 'C'
      KEnum -> 'E'
      _ -> 'U'
    builtinPreferred t = tKind t `elem` [KText, KTimestamptz, KInterval, KBool]

-- | Convert an argument to its slot: unchanged when it already is, a registered implicit cast's call,
-- or a built-in integer widening.
coerceArg :: Resolver -> Expression -> SqlType -> IO Expression
coerceArg r e slot
  | withoutModifiers (exType e) == withoutModifiers slot = pure e
  | Just c <- hostCastBetween (hostRegistry r) (exType e) slot = hostCall r (hcFunc c) [e]
  | otherwise = foldWith r (mkExpr slot (\m -> exRun e m >>= \v -> castValue (Just m) v slot)) {exNode = NAdmitted "cast" [e], exConstant = exConstant e}

isIntLiteral :: Expr -> Bool
isIntLiteral a = case unwrap a of
  Lit LInteger _ -> True
  _ -> False

-- | A built-in call; when no overload takes a host-typed argument, each host argument with exactly one
-- registered implicit cast to a built-in type converts through it and the call is tried again
-- (host-types.md §5.2 "A built-in function's slot").
callBuiltin :: Resolver -> FuncCall -> IO Expression
callBuiltin r f = callBuiltin' r f `catch` \(err :: SqlError) ->
  if errCode err `notElem` ["42883", "42804"] then throwIO err else do
    let reg = hostRegistry r
        targets = [(hcSource c, hcTarget c) | c <- hrCasts reg, hcContext c == CcImplicit, isHost (hcSource c), not (isHost (hcTarget c))]
    subs <-
      if null targets
        then pure []
        else fmap concat . forM (fArgs f) $ \a -> do
          me <- try (resolve r a Nothing) :: IO (Either SqlError Expression)
          case me of
            Right e | isHost (exType e), [t] <- [t | (s0, t) <- targets, withoutModifiers s0 == withoutModifiers (exType e)] -> do
              e' <- coerceArg r e t
              pure [(a, e')]
            _ -> pure []
    if null subs
      then throwIO err
      else do
        old <- readIORef (rSubst r)
        writeIORef (rSubst r) (subs ++ old)
        callBuiltin' r f `finally` writeIORef (rSubst r) old

callBuiltin' :: Resolver -> FuncCall -> IO Expression
callBuiltin' r f = do
  fam <- hkCall (rHooks r) r f
  case fam of
    Just e -> foldWith r e
    Nothing
      | fName f `elem` ["enum_first", "enum_last", "enum_range"] -> enumFunction r f
      | fName f == "coalesce" -> do
          when (null (fArgs f)) $ throwIO (syntaxError "COALESCE requires at least one argument")
          -- bare string literals resolve after the other inputs choose the type (types.md §5)
          let loop [] t acc = pure (reverse acc, t)
              loop (a : rest) t acc
                | isBareString a || textParam r a = loop rest t (Nothing : acc)
                | otherwise = do
                    -- an integer literal takes its own width here (types.md §6, grammar.md §51)
                    e <- resolve r a (if isIntLiteral a then Nothing else t)
                    t' <- if isNullLit a then pure t else Just <$> maybe (pure (exType e)) (\x -> throwR (common x (exType e))) t
                    loop rest t' (Just e : acc)
          -- categories are checked before any conversion: an array beside a non-array is 42804
          (pre, tPre) <- loop (fArgs f) Nothing [] `catch` \(err :: SqlError) ->
            if errCode err /= "42846" then throwIO err else do
              ts <- forM [a | a <- fArgs f, not (isNullLit a), not (isBareString a)] $ \a -> exType <$> resolve r a Nothing
              when (any ((== KArray) . tKind) ts && any ((`notElem` [KArray, KUnknown]) . tKind) ts) $
                throwIO (typeMismatch "COALESCE types cannot be matched")
              throwIO err
          let fill [] t acc = pure (reverse acc, t)
              fill ((a, me) : rest) t acc = case me of
                Just e -> fill rest t (e : acc)
                Nothing -> do
                  e <- resolve r a (case t of Just h | literalAdapts h -> Just h; _ -> Nothing)
                  t' <- Just <$> maybe (pure (exType e)) (\x -> throwR (common x (exType e))) t
                  fill rest t' (e : acc)
          (args000, t) <- fill (zip (fArgs f) pre) tPre []
          let rt = fromMaybe tText t
          -- a host argument beside a built-in common type converts through its registered implicit
          -- cast, a call (host-types.md §5.3)
          args00 <- forM args000 $ \e ->
            if isHost (exType e) && not (isHost rt) && isJust (hostCastBetween (hostRegistry r) (exType e) rt) then coerceArg r e rt else pure e
          -- a mixed-width float argument is an ordinary f32 -> f64 cast (cost.md "Mixed-width floats")
          args0 <- forM args00 $ \e -> if tKind rt == KF64 && tKind (exType e) == KF32 then widenFloat r e else pure e
          prune <- (&& tKind rt /= KDecimal) <$> readIORef (rFold r)
          let args = if prune then pruneCoalesce args0 else args0
          if prune && length args <= 1
            then pure (case args of [a] -> retype rt a; _ -> constExpr (nullOf rt))
            else do
             let e = mkExpr rt $ \m -> do
                    operation m
                    let go [] = pure (nullOf rt)
                        go (a : rest) = do
                          v <- exRun a m
                          if isNull v then go rest else castUnify m v rt
                    go args
             foldWith r e {exNode = NAdmitted "coalesce" args}
      | fName f `elem` ["row_number", "rank", "dense_rank", "percent_rank", "cume_dist", "ntile", "lag", "lead", "first_value", "last_value", "nth_value"] ->
          if windowArity (fName f) (length (fArgs f)) || fName f `elem` ["rank", "dense_rank", "percent_rank", "cume_dist"]
            then throwIO (sqlError "42809" ("window function " ++ fName f ++ " requires an OVER clause"))
            else throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))
      | fName f `elem` ["count", "sum", "avg", "min", "max", "bool_and", "bool_or", "every", "string_agg", "array_agg"] || fName f `elem` hostAggNames (hostRegistry r) ->
          throwIO (sqlError "42803" ("aggregate function " ++ fName f ++ "() is not allowed in this context"))
      | fDistinct f || fStar f || not (null (fOrder f)) || isJust (fFilter f) ->
          throwIO (sqlError "42809" (fName f ++ " is not an aggregate function"))
      | otherwise -> do
          f' <- normalizeNamed f
          -- a parameter an earlier occurrence typed is a typed argument (functions.md §9.1)
          origins <- forM (zip (fArgs f') (callOrigins (fArgs f'))) $ \(a, o) -> case unwrap a of
            Param i -> maybe o (const "value") <$> paramFixedType r i
            _ -> pure o
          args <- mapM (resolveArg r) (fArgs f')
          res <- scalarCall (fName f') args origins
          case res of
            Just e -> foldWith r (case exNode e of
                              NLeaf -> e {exNode = NCall (fName f') args}
                              _ -> e)
            Nothing -> throwIO (undefinedFunction ("function " ++ fName f ++ "() does not exist"))

-- Collated comparison ------------------------------------------------------------------------------

collatedCompare :: Meter -> Maybe Collation -> Value -> Value -> IO Ordering
collatedCompare m Nothing a b = compareM m a b
collatedCompare m (Just c) a b = case (vDatum a, vDatum b, colSortKey c) of
  (DText _, DText _, Just key) -> do
    let x = cmpText a
        y = cmpText b
    chargeN m (fromIntegral (length x + length y) * costCollate)
    kx <- throwR (key x)
    ky <- throwR (key y)
    pure (compare kx ky)
  (DArray x, DArray y, Just _) -> do
    let go [] _ = pure EQ
        go _ [] = pure EQ
        go (p : ps) (q : qs) = do
          o <-
            if isNull p || isNull q
              then pure (if isNull p == isNull q then EQ else if isNull p then GT else LT)
              else collatedCompare m (Just c) p q
          if o /= EQ then pure o else go ps qs
    o <- go (arrElems x) (arrElems y)
    if o /= EQ then pure o else pure (compareValues a b)
  _ -> compareM m a b

-- Constant folding (planner.md §3.7) ----------------------------------------------------------------

inFoldDomain :: Value -> Bool
inFoldDomain v = case vDatum v of
  DNull -> True
  DInt _ -> True
  DBool _ -> True
  DText _ -> True
  DDec _ -> True
  DBytes _ -> True
  DUuid _ _ -> True
  DFloat _ -> True
  -- the session-free datetime types; timestamptz reads the session zone (planner.md §3.7)
  DDate _ -> True
  DTs _ -> tKind (vType v) `elem` [KTimestamp, KTime]
  DInterval _ -> True
  DArray a -> all (\e -> tKind (vType e) /= KArray && inFoldDomain e) (arrElems a)
  _ -> False

-- planner.md §3.7. The matcher may choose an immutable overload of a
-- stable name. A trapping call is tried under the private meter, while a
-- regular expression always uses the statement's meter.
immutableCall :: String -> [Expression] -> Bool
immutableCall n args
  | "regexp_" `isPrefixOf` n || n `elem` ["similar_to_escape", "extract", "timezone", "nullif"] = False
  | n `elem` ["like", "not like", "ilike", "not ilike", "div", "gcd", "lcm", "width_bucket", "num_nulls", "num_nonnulls"] = True
  | n == "||" = all ((`elem` [KText, KBytea]) . tKind . exType) args
  | n `elem` ["date_trunc", "to_char"] = all ((/= KTimestamptz) . tKind . exType) args
  | otherwise =
      let fs = MS.findWithDefault [] n immutableRows
          matching = filter ((== length args) . ffArity) fs
          candidates = if null matching then fs else matching
       in not (null candidates) && all ((== "immutable") . ffVolatility) candidates

immutableRows :: MS.Map String [FunctionFact]
immutableRows = MS.fromListWith (++) [(ffName f, [f]) | f <- functionFacts]

-- | The environment's host registry (host-types.md).
hostRegistry :: Resolver -> HostRegistry
hostRegistry r = maybe emptyRegistry (envHost . mEnv) (rMeter r)

-- | A host function call node (extensibility.md §4.2): it charges the declared cost and guards,
-- evaluates every argument, yields NULL for a NULL one, then runs the kernel.
hostCall :: Resolver -> HostFunc -> [Expression] -> IO Expression
hostCall r f args = modifyIORef' (rHostCalls r) (+ 1) >> foldWith r (mkExpr (hfResult f) run) {exNode = NCall ("host:" ++ hfName f) args}
  where
    run m = do
      chargeN m (fromIntegral (hfCost f))
      vs <- mapM (\a -> exRun a m) args
      if any isNull vs
        then pure (nullOf (hfResult f))
        else case hfKernel f vs >>= hostCheck of
          Right v -> pure v
          Left (c, msg) -> throwIO (sqlError c msg)

-- | A cast to or from a host type (host-types.md §5): identity, a registered cast, the I/O casts
-- through text, else 42804 to a host type and 0A000 from one.
hostCastExpr :: Resolver -> Expr -> Expression -> SqlType -> IO Expression
hostCastExpr r value operand target
  | isNullLit value = pure (constExpr (nullOf target))
  | from == target = pure operand
  | Just c <- hostCastBetween (hostRegistry r) from target = do
      e <- hostCall r (hcFunc c) [operand]
      -- a varchar(n) target coerces the cast's result (host-types.md §5.2)
      if tKind target == KText && tMaxLength target >= 0 then pure e {exType = target, exRun = \m -> exRun e m >>= \v -> castValue (Just m) v target} else pure e
  | isHost target, isStr value = case hostInput target (strOf value) of
      Right hv -> pure (constExpr hv)
      Left (c, msg) -> throwIO (sqlError c msg)
  | isHost target, tKind from `elem` [KText, KBpchar, KUnknown] =
      foldWith r (mkExpr target (\m -> do
        operation m
        v <- exRun operand m
        if isNull v then pure (nullOf target) else case hostInput target (renderValue utcZone v) of
          Right hv -> pure hv
          Left (c, msg) -> throwIO (sqlError c msg))) {exNode = NAdmitted "cast" [operand]}
  | isHost from, tKind target `elem` [KText, KBpchar] =
      foldWith r (mkExpr target (\m -> do
        operation m
        v <- exRun operand m
        if isNull v then pure (nullOf target) else case vDatum v of
          _ -> castValue (Just m) (Value tText (DText (hostOutput v))) target)) {exNode = NAdmitted "cast" [operand]}
  | otherwise = throwIO (sqlError "42846" ("cannot cast type " ++ typeName from ++ " to " ++ typeName target))
  where
    from = exType operand
    isStr v = case v of
      Lit LString _ -> True
      Paren x -> isStr x
      _ -> False
    strOf v = case v of
      Lit LString t -> t
      Paren x -> strOf x
      _ -> ""

foldWith :: Resolver -> Expression -> IO Expression
foldWith r e = do
  on <- readIORef (rFold r)
  if on then foldExpression (maybe emptyEnvironment mEnv (rMeter r)) e else pure e

foldExpression :: Environment -> Expression -> IO Expression
foldExpression env e = do
  return e >>= \x -> case exNode x of
    NLeaf -> pure x
    NConst -> pure x
    NColumn _ -> pure x
    NParam _ _ -> pure x
    NCall n args | immutableCall n args -> attempt x args True
    -- an immutable host call over constants folds: host code under the purity rule (host-types.md §10)
    NCall n args | "host:" `isPrefixOf` n -> attempt x args True
    NCall _ _ -> pure x
    NSub {} -> pure x
    NInSub {} -> pure x
    NNotInSub {} -> pure x
    NOuter _ -> pure x
    NIn _ _ -> pure x
    NChain _ -> pure x
    node -> do
      let operands = case node of
            NAdmitted _ os -> os
            NAnd l rr -> [l, rr]
            NOr l rr -> [l, rr]
            NCompare _ l rr -> [l, rr]
            _ -> []
      attempt x operands False
  where
    attempt x operands call = do
      -- bpchar is outside the fold domain (planner.md §3.7 lists text, not bpchar): a bpchar
      -- constant is an operand, but a node producing one (or a bpchar array) stays as written,
      -- except a literal's own cast to bpchar, which is the constant itself
      let bpcharIn v = case vDatum v of
            DArray a -> any bpcharIn (arrElems a)
            _ -> tKind (vType v) == KBpchar
          literalCast = case exNode x of
            NAdmitted "cast" [o] -> (case exNode o of NConst -> True; _ -> False) && tKind (exType o) `elem` [KText, KUnknown] && tKind (exType x) == KBpchar
            _ -> False
          operandOk v = inFoldDomain v && not (tKind (vType v) == KArray && bpcharIn v)
          resultOk v = inFoldDomain v && (not (bpcharIn v) || literalCast)
          -- Comparing or subtracting resolved instants uses only UTC microseconds
          -- (planner.md §3.7). A calendar shift or render still needs the zone.
          instantPair = case exNode x of
            NCompare _ l r -> instants l r
            NAdmitted k [l, r] -> (k `elem` ["distinct", "notdistinct"] || (k == "arith" && tKind (exType x) == KInterval)) && instants l r
            _ -> False
          instants l r = all ((== KTimestamptz) . tKind . exType) [l, r]
          allConst = all (maybe False (\v -> instantPair || operandOk v) . exFolded) operands
      folded <-
        if allConst
          then do
            sc <- newSessionCost
            fm <- newMeter sc 10000 0 0 utcZone env mempty
            res <- try (exRun x fm) :: IO (Either SqlError Value)
            reserved <- readIORef (mScalarUsed fm)
            case res of
              -- a function call's output is bounded at 1024 payload bytes (planner.md §3.7)
              Right v | reserved == 0, resultOk v, not call || payload v <= 1024 -> pure (Just ((constExpr v) {exType = exType x, exColl = exColl x}))
              _ -> pure Nothing
          else pure Nothing
      case folded of
        Just f -> pure f
        Nothing -> pure (connective x)
    connective x = case exNode x of
      NAnd l rr -> case exFolded l of
        Just v | not (isNull v) && tKind (vType v) == KBool -> if not (boolOf v) then constExpr (vBool False) else rr
        _ -> case exFolded rr of
          Just v | not (isNull v) && tKind (vType v) == KBool && boolOf v -> l
          _ -> x
      NOr l rr -> case exFolded l of
        Just v | not (isNull v) && tKind (vType v) == KBool -> if boolOf v then constExpr (vBool True) else rr
        _ -> case exFolded rr of
          Just v | not (isNull v) && tKind (vType v) == KBool && not (boolOf v) -> l
          _ -> x
      _ -> x

-- Planner inspection ----------------------------------------------------------------------------

-- | A conjunct's syntax with each virtual generated column reference replaced by its generation
-- expression, so its node count is the expansion's (generated-columns.md §5.1).
virtualSyntax :: Resolver -> Expr -> Expr
virtualSyntax r e
  | null table = e
  | otherwise = substitute table e
  where
    table =
      concat
        [ [(ColName [bName b], body) | not (bQualifiedOnly b)] ++ [(ColName (bQualifier b ++ [bName b]), body)] ++ [(ColName [last (bQualifier b), bName b], body) | not (null (bQualifier b))]
        | b <- rBindings r
        , Just gi <- [bGen b]
        , let body = case giExpr gi of
                Stored _ x -> x
                x -> x
        ]

-- | Node count used for conjunct ordering (planner.md §3.0), on the folded tree.
exprNodesE :: Expression -> Expr -> Int64
exprNodesE e syntax = case exFolded e of
  Just _ -> 0
  Nothing -> exprNodes syntax

exprNodes :: Expr -> Int64
exprNodes = \case
  -- a constant subtree folds at plan time, so it counts no node (planner.md §3.7)
  e | foldsToConstant e -> 0
  Lit _ _ -> 0
  ColName _ -> 0
  Param _ -> 0
  Star _ -> 0
  Stored _ e -> exprNodes e
  Subquery _ -> 1
  Exists _ -> 1
  In s _ (Just _) _ -> 1 + exprNodes s
  In s vs Nothing neg -> fromIntegral (max 0 (length vs - 1)) + fromIntegral (length vs) * (1 + exprNodes s) + (if neg then 1 else 0) + sum (map exprNodes vs)
  Between s lo hi neg -> 3 + (if neg then 1 else 0) + 2 * exprNodes s + exprNodes lo + exprNodes hi
  e -> 1 + sum (map exprNodes (children e))

-- | The node count on the folded tree (planner.md §3.0): a constant-shaped subtree of the admitted
-- kinds counts no node when its plan-time fold succeeds, and keeps its nodes when the fold fails.
exprNodesIO :: Resolver -> Expr -> IO Int64
exprNodesIO r = go
  where
    go e
      | constantShape e = do
          ok <- folds e
          if ok then pure 0 else structural e
      | otherwise = structural e
    structural = \case
      Lit _ _ -> pure 0
      ColName _ -> pure 0
      Param _ -> pure 0
      Star _ -> pure 0
      Stored _ e -> go e
      Subquery _ -> pure 1
      Exists _ -> pure 1
      In s _ (Just _) _ -> (1 +) <$> go s
      In s vs Nothing neg -> do
        ns <- go s
        vn <- sum <$> mapM go vs
        pure (fromIntegral (max 0 (length vs - 1)) + fromIntegral (length vs) * (1 + ns) + (if neg then 1 else 0) + vn)
      Between s lo hi neg -> do
        ns <- go s
        l <- go lo
        h <- go hi
        pure (3 + (if neg then 1 else 0) + 2 * ns + l + h)
      -- a quantified comparison counts one more per element the estimator knows (estimator.md §8.2)
      Quantified _ subj _ (Just arr) Nothing -> do
        ns <- go subj
        na <- go arr
        k <- knownElements arr
        pure (1 + ns + na + k)
      e -> (1 +) . sum <$> mapM go (children e)
    knownElements arr = case unwrap arr of
      ArrayCtor es Nothing -> pure (fromIntegral (length es))
      Param i
        | i >= 1 && i <= length (rArgs r) ->
            let v = rArgs r !! (i - 1)
             in pure (if tKind (vType v) == KArray && not (isNull v) then fromIntegral (length (arrElems (arrOf v))) else 0)
        | otherwise -> pure 0
      e | constantShape e -> case rMeter r of
            Just m -> do
              res <- try (unmetered m (resolve r e Nothing))
              pure $ case (res :: Either SqlError Expression) of
                Right x | Just v <- exFolded x, tKind (vType v) == KArray, not (isNull v) -> fromIntegral (length (arrElems (arrOf v)))
                _ -> 0
            Nothing -> pure 0
      _ -> pure 0
    folds e = case rMeter r of
      Nothing -> pure (foldsToConstant e)
      Just m -> do
        res <- try (unmetered m (resolve r e Nothing))
        pure $ case res of
          Right x -> isJust (exFolded x)
          Left (_ :: SqlError) -> False

-- | Syntax built only from literals through the kinds the plan-time fold admits (planner.md §3.7).
constantShape :: Expr -> Bool
constantShape = \case
  Lit _ _ -> True
  Unary op x -> op `elem` ["-", "+", "not", "is null", "is not null"] && constantShape x
  Binary op a b -> op `elem` ["+", "-", "*", "/", "%", "=", "<>", "<", "<=", ">", ">=", "and", "or", "||"] && constantShape a && constantShape b
  Paren x -> constantShape x
  Cast x _ -> constantShape x
  ArrayCtor es Nothing -> all constantShape es
  Conditional subj arms els -> maybe True constantShape subj && all (\(c, v) -> constantShape c && constantShape v) arms && constantShape els
  Extrema _ es -> all constantShape es
  Call f | fName f == "coalesce" && not (fStar f) && null (fOrder f) && isNothing (fFilter f) -> all constantShape (fArgs f)
  _ -> False

-- | Syntax that the plan-time fold reduces to a constant: literals under signs, arithmetic, casts,
-- parentheses and ARRAY[…] constructors.
foldsToConstant :: Expr -> Bool
foldsToConstant = \case
  Lit _ _ -> True
  Unary op x -> op `elem` ["-", "+"] && foldsToConstant x
  Binary op a b -> op `elem` ["+", "-", "*", "/"] && foldsToConstant a && foldsToConstant b
  Paren x -> foldsToConstant x
  ArrayCtor es Nothing -> all foldsToConstant es
  _ -> False

-- The ordering key in planner.md §3.0 uses actual correlation, which
-- is only known after resolution. An initplan and an outer column by
-- itself are both ordinary operands for this purpose.
exprCorrelated :: Expression -> Bool
exprCorrelated e = case exNode e of
  NSub correlated _ xs -> correlated || any exprCorrelated xs
  NInSub _ s _ -> exprCorrelated s
  NNotInSub _ s _ -> exprCorrelated s
  NCall _ xs -> any exprCorrelated xs
  NAdmitted _ xs -> any exprCorrelated xs
  NCompare _ l r -> exprCorrelated l || exprCorrelated r
  NAnd l r -> exprCorrelated l || exprCorrelated r
  NOr l r -> exprCorrelated l || exprCorrelated r
  NIn s xs -> any exprCorrelated (s : xs)
  NChain xs -> any exprCorrelated xs
  _ -> False
