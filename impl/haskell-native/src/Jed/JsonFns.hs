-- | The classic json/jsonb operator and function surface (spec/design/json-sql-functions.md §1–§2):
-- accessors (the json overloads walk the validated text verbatim, §1.1), containment and key
-- existence (§1.2), concatenation and deletion, the JSON image of a value (§2.2), the builders,
-- the processing functions, and the path mutators (§2.1). Every operator and call charges one
-- operator_eval; growth kernels charge scalar_byte × payload(result) unless every operand is
-- constant (cost.md §8.1).
module Jed.JsonFns
  ( jsonBinary
  , jsonResolvedOp
  , jsonCall
  , jsonImage
  , jsonbImage
  , Raw (..)
  , rawParse
  , rawText
  , contains
  , existsKey
  , jsonbKeyText
  ) where

import Control.Exception (throwIO)
import Control.Monad (forM, forM_, unless, when, zipWithM)
import Data.Char (isDigit, isSpace)
import Data.Int (Int64)
import Data.List (isSuffixOf)
import Data.Maybe (fromMaybe, isJust, isNothing)
import qualified Data.Map.Strict as M
import Jed.Ast
import Jed.AstUtil
import Jed.Casts (castValue, throwR)
import Jed.Decimal
import Jed.Error
import Jed.Expr
import Jed.Gen.Costs
import Jed.JsonCore
import Jed.JsonTypes
import Jed.Meter
import Jed.Payload (payload)
import Jed.Render
import Jed.Resolve (resolve)
import Jed.Types
import Jed.Utf8 (utf8Length)
import Jed.Value

isJsonT, isJsonbT :: SqlType -> Bool
isJsonT t = tKind t == KJson
isJsonbT t = tKind t == KJsonb

opNotExist :: String -> SqlType -> SqlType -> SqlError
opNotExist op a b = undefinedFunction ("operator does not exist: " ++ typeName a ++ " " ++ op ++ " " ++ typeName b)

jsonOps :: [String]
jsonOps = ["->", "->>", "#>", "#>>", "@>", "<@", "?", "?|", "?&", "#-"]

-- | jsonb `-` and `||` over operands the resolver already resolved (no second resolution).
jsonResolvedOp :: String -> Expression -> Expression -> IO (Maybe Expression)
jsonResolvedOp op x y = do
  let xt = exType x
      yt = exType y
  case op of
    "||"
      | isJsonbT xt && isJsonbT yt -> Just <$> build op x y
      | otherwise -> pure Nothing
    "-"
      | isJsonbT xt && (tKind yt == KText || isInteger yt || (tKind yt == KArray && fmap tKind (tElement yt) == Just KText)) -> Just <$> build op x y
      | otherwise -> throwIO (opNotExist op xt yt)
    _ -> pure Nothing

-- | A unknown-literal operand adapts to the operator's declared type.
hinted :: Resolver -> Expr -> SqlType -> IO Expression
hinted r syn t = resolve r syn (Just t)

isStringLit :: Expr -> Bool
isStringLit e = case unwrap e of
  Lit LString _ -> True
  _ -> False

isNullLitE :: Expr -> Bool
isNullLitE e = case unwrap e of
  Lit LWord "null" -> True
  _ -> False

-- | Resolve a json/jsonb binary operator, or Nothing to fall through.
jsonBinary :: Resolver -> String -> Expr -> Expr -> IO (Maybe Expression)
jsonBinary r op a b
  | op `notElem` jsonOps = pure Nothing
  | otherwise = do
      x0 <- resolve r a Nothing
      let xt = exType x0
      if isJsonT xt || isJsonbT xt
        then Just <$> withLeft x0
        else
          if op `elem` ["<@", "@>", "||"] && (isStringLit a || isNullLitE a)
            then do
              y0 <- resolve r b Nothing
              if isJsonbT (exType y0)
                then do
                  x <- hinted r a tJsonb
                  Just <$> build op x y0
                else pure Nothing
            else pure Nothing
  where
    withLeft x = do
      let xt = exType x
      case op of
        _ | op `elem` ["->", "->>"] -> do
          y0 <- resolve r b Nothing
          y <- if tKind (exType y0) == KUnknown then hinted r b tText else pure y0
          let yt = exType y
          unless (tKind yt == KText || isInteger yt) $ throwIO (opNotExist op xt yt)
          build op x y
        _ | op `elem` ["#>", "#>>", "#-"] -> do
          y <- resolve r b (Just (tArray tText))
          unless (tKind (exType y) == KArray && fmap tKind (tElement (exType y)) == Just KText) $ throwIO (opNotExist op xt (exType y))
          when (op == "#-" && not (isJsonbT xt)) $ throwIO (opNotExist op xt (exType y))
          build op x y
        _ | op `elem` ["@>", "<@", "||"] -> do
          unless (isJsonbT xt) $ do
            y0 <- resolve r b Nothing
            throwIO (opNotExist op xt (exType y0))
          y <- resolve r b (Just tJsonb)
          unless (isJsonbT (exType y)) $
            if op == "||" then throwIO (opNotExist op xt (exType y)) else throwIO (opNotExist op xt (exType y))
          build op x y
        "?" -> do
          y <- resolve r b (Just tText)
          unless (isJsonbT xt && tKind (exType y) == KText) $ throwIO (opNotExist op xt (exType y))
          build op x y
        _ | op `elem` ["?|", "?&"] -> do
          y <- resolve r b (Just (tArray tText))
          unless (isJsonbT xt && tKind (exType y) == KArray && fmap tKind (tElement (exType y)) == Just KText) $ throwIO (opNotExist op xt (exType y))
          build op x y
        "-" -> do
          y0 <- resolve r b Nothing
          y <- if tKind (exType y0) == KUnknown then hinted r b tText else pure y0
          let yt = exType y
          unless (isJsonbT xt && (tKind yt == KText || isInteger yt || (tKind yt == KArray && fmap tKind (tElement yt) == Just KText))) $ throwIO (opNotExist op xt yt)
          build op x y
        _ -> throwIO (opNotExist op xt tUnknown)

-- | The operator node over resolved operands.
build :: String -> Expression -> Expression -> IO Expression
build op x y = do
  let xt = exType x
      rt = case op of
        "->" -> xt
        "#>" -> xt
        "->>" -> tText
        "#>>" -> tText
        _ | op `elem` ["@>", "<@", "?", "?|", "?&"] -> tBool
        _ -> tJsonb
      allConst = exConstant x && exConstant y
  pure . (\e -> e {exNode = NCall op [x, y], exConstant = allConst}) . mkExpr rt $ \m -> do
    operation m
    xv <- exRun x m
    yv <- exRun y m
    if isNull xv || isNull yv
      then pure (nullOf rt)
      else do
        out <- evalOp (not allConst) m op xv yv
        when (growth op out && not allConst && not (isNull out)) $ scalarInput m (payload out)
        pure out
  where
    growth o out = o == "||" || (o `elem` ["->>", "#>>"] && containerText out)
    containerText _ = False

-- | Evaluate one operator over non-NULL operands.
-- | (The flag: whether a rendered container member charges its bytes — not for constant operands.)
evalOp :: Bool -> Meter -> String -> Value -> Value -> IO Value
evalOp chargeRender m op xv yv = case vDatum xv of
  DJson txt -> jsonTextOp m op txt yv
  DJsonb j -> case op of
    "->" -> pure (maybe (nullOf tJsonb) vJsonb (jsonbStep True j yv))
    "->>" -> do
      let res = jsonbStep True j yv
      textOf' m res
    "#>" -> pure (maybe (nullOf tJsonb) vJsonb (jsonbPath j (pathOf yv)))
    "#>>" -> textOf' m (jsonbPath j (pathOf yv))
    "@>" -> pure (vBool (contains True j (jsonOf yv)))
    "<@" -> pure (vBool (contains True (jsonOf yv) j))
    "?" -> pure (vBool (existsKey j (textOf yv)))
    "?|" -> pure (vBool (any (existsKey j) [s | Just s <- textElems yv]))
    "?&" -> pure (vBool (all (existsKey j) [s | Just s <- textElems yv]))
    "||" -> do
      let res = canonicalJson (concatJson j (jsonOf yv))
      throwR (checkJsonDepth res)
      pure (vJsonb res)
    "-" -> vJsonb <$> deleteOp j yv
    "#-" -> do
      when (arrayDims yv > 1) $ throwIO (sqlError "2202E" "wrong number of array subscripts")
      vJsonb <$> deletePath j (pathOf yv)
    _ -> throwIO (featureNotSupported ("jsonb operator " ++ op))
  _ -> throwIO (featureNotSupported ("json operator " ++ op))
  where
    textOf' meter res = case res of
      Nothing -> pure (nullOf tText)
      Just JNull -> pure (nullOf tText)
      Just (JString s) -> pure (vText s)
      Just c@(JArray _) -> rendered meter c
      Just c@(JObject _) -> rendered meter c
      Just other -> pure (vText (renderJson other))
    rendered meter c = do
      let t = renderJson c
      when chargeRender $ scalarInput meter (fromIntegral (utf8Length t))
      pure (vText t)

jsonOf :: Value -> Json
jsonOf v = case vDatum v of
  DJsonb j -> j
  DJson t -> either (const JNull) canonicalJson (parseJson True t)
  _ -> JNull

textElems :: Value -> [Maybe String]
textElems v = case vDatum v of
  DArray a -> [if isNull e then Nothing else Just (textOf e) | e <- arrElems a]
  _ -> []

-- | A path's elements (NULL as Nothing); a multidimensional array is rejected by the mutators.
pathOf :: Value -> [Maybe String]
pathOf = textElems

arrayDims :: Value -> Int
arrayDims v = case vDatum v of
  DArray a -> length (arrDims a)
  _ -> 0

-- | PostgreSQL's strtoint for a path step: optional leading whitespace, an optional sign, digits to
-- the end, within i32.
stepIndex :: String -> Maybe Integer
stepIndex s0 =
  let s1 = dropWhile isSpace s0
      (sign, s2) = case s1 of
        ('-' : r) -> (-1, r)
        ('+' : r) -> (1, r)
        _ -> (1, s1)
   in if not (null s2) && all isDigit s2 && length s2 <= 12
        then let n = sign * read s2 in if n >= -2147483648 && n <= 2147483647 then Just n else Nothing
        else Nothing

-- | One jsonb step by a text key or an integer index; at the operator's root a scalar is a
-- one-element pseudo-array.
jsonbStep :: Bool -> Json -> Value -> Maybe Json
jsonbStep root j k = case vDatum k of
  DText key -> jsonGet key j
  DInt i -> case j of
    JArray _ -> jsonIndex (toInteger i) j
    JObject _ -> Nothing
    scalar | root -> jsonIndex (toInteger i) (JArray [scalar])
    _ -> Nothing
  _ -> Nothing

jsonbPath :: Json -> [Maybe String] -> Maybe Json
jsonbPath j [] = Just j
jsonbPath j (Nothing : _) = const Nothing j
jsonbPath j (Just s : rest) = case j of
  JObject _ -> jsonGet s j >>= \c -> jsonbPath c rest
  JArray _ -> stepIndex s >>= \i -> jsonIndex i j >>= \c -> jsonbPath c rest
  _ -> Nothing

-- | PostgreSQL's JsonbDeepContains (§1.2).
contains :: Bool -> Json -> Json -> Bool
contains top a b = case (a, b) of
  (JObject ams, JObject bms) -> all (\(k, bv) -> maybe False (\av -> sameKind av bv && memberContains av bv) (jsonGet k (JObject ams))) bms
  (JArray as, JArray bs) -> all (\bv -> any (\av -> elemMatch av bv) as) bs
  (JArray as, _) | top && scalar b -> any (\av -> scalar av && scalarEq av b) as
  _ | scalar a && scalar b -> scalarEq a b
  _ -> False
  where
    sameKind x y = jsonKindOrd x == jsonKindOrd y
    memberContains av bv
      | scalar av = scalarEq av bv
      | otherwise = contains False av bv
    elemMatch av bv
      | scalar bv = scalar av && scalarEq av bv
      | otherwise = sameKind av bv && contains False av bv
    scalar x = case x of
      JArray _ -> False
      JObject _ -> False
      _ -> True
    scalarEq x y = compareJson x y == EQ && jsonKindOrd x == jsonKindOrd y

-- | a ? k: a key of a top-level object, a string element of a top-level array, or an equal
-- top-level string.
existsKey :: Json -> String -> Bool
existsKey j k = case j of
  JObject ms -> any ((== k) . fst) ms
  JArray xs -> any (\x -> case x of JString s -> s == k; _ -> False) xs
  JString s -> s == k
  _ -> False

-- | jsonb ||: objects merge (right wins), arrays concatenate, anything else wraps into an array.
concatJson :: Json -> Json -> Json
concatJson a b = case (a, b) of
  (JObject x, JObject y) -> JObject (x ++ y)
  (JArray x, JArray y) -> JArray (x ++ y)
  (JArray x, _) -> JArray (x ++ [b])
  (_, JArray y) -> JArray (a : y)
  _ -> JArray [a, b]

deleteOp :: Json -> Value -> IO Json
deleteOp j k = case vDatum k of
  DText key -> case j of
    JObject ms -> pure (JObject [(n, v) | (n, v) <- ms, n /= key])
    JArray xs -> pure (JArray [x | x <- xs, case x of JString s -> s /= key; _ -> True])
    _ -> throwIO (sqlError "22023" "cannot delete from scalar")
  DInt i -> case j of
    JArray xs ->
      let n = toInteger (length xs)
          idx = if toInteger i < 0 then toInteger i + n else toInteger i
       in pure (JArray [x | (p, x) <- zip [0 ..] xs, p /= idx])
    JObject _ -> throwIO (sqlError "22023" "cannot delete from object using integer index")
    _ -> throwIO (sqlError "22023" "cannot delete from scalar")
  DArray _ -> do
    when (arrayDims k > 1) $ throwIO (sqlError "2202E" "wrong number of array subscripts")
    case j of
      JObject ms -> do
        let keys = [s | Just s <- textElems k]
        pure (if null keys then j else JObject [(n, v) | (n, v) <- ms, n `notElem` keys])
      JArray xs -> do
        let keys = [s | Just s <- textElems k]
        pure (JArray [x | x <- xs, case x of JString s -> s `notElem` keys; _ -> True])
      _ -> throwIO (sqlError "22023" "cannot delete from scalar")
  _ -> pure j

-- The path walk (§2.1) ------------------------------------------------------------------------------

data PathMode = PmSet Json Bool | PmInsert Json Bool | PmDelete

-- | PostgreSQL's setPath over the steps of §2.1 (the scalar/empty/NULL checks run in its order).
walkPath :: PathMode -> Json -> [Maybe String] -> IO Json
walkPath mode root path = do
  let isScalar = case root of JArray _ -> False; JObject _ -> False; _ -> True
  when isScalar $ throwIO (sqlError "22023" (case mode of PmDelete -> "cannot delete path in scalar"; _ -> "cannot set path in scalar"))
  let emptyContainer = case root of JArray [] -> True; JObject [] -> True; _ -> False
      shortcut = case mode of
        PmSet _ create -> emptyContainer && not create
        PmDelete -> emptyContainer
        PmInsert _ _ -> False
  if shortcut || null path then pure root else go root path 1
  where
    go node steps pos = case steps of
      [] -> pure node
      (Nothing : _) -> throwIO (sqlError "22004" ("path element at position " ++ show (pos :: Int) ++ " is null"))
      (Just s : rest) -> case node of
        JObject ms -> objectStep ms s rest pos
        JArray xs -> do
          i <- maybe (throwIO (invalidText ("path element at position " ++ show pos ++ " is not an integer: \"" ++ s ++ "\""))) pure (stepIndex s)
          arrayStep xs i rest pos
        _ -> pure node
    objectStep ms key rest pos
      | null rest = case lookup key ms of
          Just _ -> case mode of
            PmSet v _ -> pure (JObject [(k, if k == key then v else old) | (k, old) <- ms])
            PmDelete -> pure (JObject [(k, v) | (k, v) <- ms, k /= key])
            PmInsert _ _ -> throwIO (sqlError "22023" "cannot replace existing key")
          Nothing -> case mode of
            PmSet v True -> pure (JObject (ms ++ [(key, v)]))
            PmInsert v _ -> pure (JObject (ms ++ [(key, v)]))
            _ -> pure (JObject ms)
      | otherwise = case lookup key ms of
          Just child -> do
            child' <- go child rest (pos + 1)
            pure (JObject [(k, if k == key then child' else v) | (k, v) <- ms])
          Nothing -> pure (JObject ms)
    arrayStep xs i rest pos = do
      let n = toInteger (length xs)
          idx0 = if i < 0 then i + n else i
      if null rest
        then case mode of
          PmSet v create
            | idx0 >= 0 && idx0 < n -> pure (JArray [if p == idx0 then v else x | (p, x) <- zip [0 ..] xs])
            | create && idx0 < 0 -> pure (JArray (v : xs))
            | create -> pure (JArray (xs ++ [v]))
            | otherwise -> pure (JArray xs)
          PmDelete
            | idx0 >= 0 && idx0 < n -> pure (JArray [x | (p, x) <- zip [0 ..] xs, p /= idx0])
            | otherwise -> pure (JArray xs)
          PmInsert v after
            | idx0 < 0 -> pure (JArray (v : xs))
            | idx0 >= n -> pure (JArray (xs ++ [v]))
            | otherwise ->
                let at = if after then idx0 + 1 else idx0
                 in pure (JArray (take (fromInteger at) xs ++ [v] ++ drop (fromInteger at) xs))
        else
          if idx0 >= 0 && idx0 < n
            then do
              child' <- go (xs !! fromInteger idx0) rest (pos + 1)
              pure (JArray [if p == idx0 then child' else x | (p, x) <- zip [0 ..] xs])
            else pure (JArray xs)

deletePath :: Json -> [Maybe String] -> IO Json
deletePath j path = walkPath PmDelete j path

-- The json (text) overloads: a verbatim span walk (§1.1) -----------------------------------------------

-- | A parsed json text node that keeps its exact source text (trimmed).
data Raw = RObj [(String, Raw)] String | RArr [Raw] String | RScal Json String

rawText :: Raw -> String
rawText = \case
  RObj _ t -> t
  RArr _ t -> t
  RScal _ t -> t

rawParse :: String -> Maybe Raw
rawParse s = case node (dropWhile isWsC s) of
  Just (r, _) -> Just r
  Nothing -> Nothing
  where
    isWsC c = c == ' ' || c == '\n' || c == '\r' || c == '\t'
    node str = case str of
      ('{' : rest) -> members [] (dropWhile isWsC rest) str
      ('[' : rest) -> elems [] (dropWhile isWsC rest) str
      _ -> scalarTok str
    span' start rest = take (length start - length rest) start
    members acc ('}' : rest) start = Just (RObj (reverse acc) (span' start rest), rest)
    members acc str start = do
      (k, r1) <- stringTok str
      case dropWhile isWsC r1 of
        (':' : r2) -> do
          (v, r3) <- node (dropWhile isWsC r2)
          case dropWhile isWsC r3 of
            (',' : r4) -> members ((k, v) : acc) (dropWhile isWsC r4) start
            ('}' : r4) -> Just (RObj (reverse ((k, v) : acc)) (span' start r4), r4)
            _ -> Nothing
        _ -> Nothing
    elems acc (']' : rest) start = Just (RArr (reverse acc) (span' start rest), rest)
    elems acc str start = do
      (v, r1) <- node str
      case dropWhile isWsC r1 of
        (',' : r2) -> elems (v : acc) (dropWhile isWsC r2) start
        (']' : r2) -> Just (RArr (reverse (v : acc)) (span' start r2), r2)
        _ -> Nothing
    stringTok str = case str of
      ('"' : rest) ->
        let go acc (c : cs)
              | c == '\\' = case cs of
                  (d : ds) -> go (d : c : acc) ds
                  [] -> Nothing
              | c == '"' = Just (reverse acc, cs)
              | otherwise = go (c : acc) cs
            go _ [] = Nothing
         in do
              (body, r) <- go [] rest
              case parseJson False ("\"" ++ body ++ "\"") of
                Right (JString k) -> Just (k, r)
                _ -> Nothing
      _ -> Nothing
    scalarTok str = case str of
      ('"' : _) -> do
        (k, r) <- stringTok str
        Just (RScal (JString k) (span' str r), r)
      _ ->
        let (tok, r) = break (\c -> c `elem` (",]}" :: String) || isWsC c) str
         in case parseJson True tok of
              Right j -> Just (RScal j tok, r)
              Left _ -> Nothing

-- | The json accessor overloads over the verbatim text.
jsonTextOp :: Meter -> String -> String -> Value -> IO Value
jsonTextOp _ op txt k
  -- a NULL path step short-circuits before any lexing; otherwise the accessors de-escape the
  -- whole document (json.md §4.2)
  | op `elem` ["#>", "#>>"], DArray a <- vDatum k, any isNull (arrElems a) = pure (nullOf (if op == "#>" then tJson else tText))
  | Left e <- decodeCheck txt = throwIO e
  | otherwise = case rawParse txt of
  Nothing -> throwIO (invalidText "invalid input syntax for type json")
  Just root -> case op of
    "->" -> pure (maybe (nullOf tJson) (vJson . rawText) (rawStep True root k))
    "->>" -> pure (asText (rawStep True root k))
    "#>" -> pure (maybe (nullOf tJson) (\r -> vJson (wholeText r)) (rawPath root (pathOf k)))
    "#>>" -> pure $ case (rawPath root (pathOf k), pathOf k) of
      (Just (RScal j _), []) | not (isStr j) && not (isNullJ j) -> vText (reverse (dropWhile isSpace (reverse txt)))
      (res, _) -> asText res
    _ -> throwIO (opNotExist op tJson (vType k))
  where
    asText = \case
      Nothing -> nullOf tText
      Just (RScal JNull _) -> nullOf tText
      Just (RScal (JString s) _) -> vText s
      Just r -> vText (rawText r)
    isStr = \case
      JString _ -> True
      _ -> False
    isNullJ = \case
      JNull -> True
      _ -> False
    -- an empty path returns a scalar from the start of the text (leading whitespace kept)
    wholeText r = case r of
      RScal _ _ | null (pathOf k) -> reverse (dropWhile isSpace (reverse txt))
      _ -> rawText r

rawStep :: Bool -> Raw -> Value -> Maybe Raw
rawStep _ r k = case (r, vDatum k) of
  (RObj ms _, DText key) -> case [v | (n, v) <- ms, n == key] of
    [] -> Nothing
    vs -> Just (last vs)
  (RArr xs _, DInt i) ->
    let n = toInteger (length xs)
        idx = if toInteger i < 0 then toInteger i + n else toInteger i
     in if idx >= 0 && idx < n then Just (xs !! fromInteger idx) else Nothing
  _ -> Nothing

-- | The json #> walk, PostgreSQL's streaming get_worker: an object step matches every member of
-- that name (the last match wins), and a negative index is rebased onto the length of the first
-- array met at its depth anywhere in document order, the rebased index then applying to every later
-- array at that depth (§1.1).
rawPath :: Raw -> [Maybe String] -> Maybe Raw
rawPath r path
  | any isNothing path = Nothing
  | null path = Just r
  | otherwise =
      let steps = [s | Just s <- path]
          npath = length steps
          idx0 = [maybe Nothing Just (stepIndex s) | s <- steps]
          (matches, _) = walk steps npath r 0 True idx0
       in if null matches then Nothing else Just (last matches)
  where
    walk steps npath node level ok st
      | ok && level == npath = ([node], st)
      | level >= npath = ([], st)
      | otherwise = case node of
          RArr xs _ ->
            let n = toInteger (length xs)
                st1 = case st !! level of
                  Just i | i < 0 && negate i <= n -> take level st ++ [Just (i + n)] ++ drop (level + 1) st
                  _ -> st
                go [] acc s' = (acc, s')
                go ((p, x) : rest) acc s' =
                  let childOk = ok && (s' !! level) == Just p
                      (ms, s'') = walk steps npath x (level + 1) childOk s'
                   in go rest (acc ++ ms) s''
             in go (zip [0 ..] xs) [] st1
          RObj ms _ ->
            let go [] acc s' = (acc, s')
                go ((k, v) : rest) acc s' =
                  let childOk = ok && k == steps !! level
                      (found, s'') = walk steps npath v (level + 1) childOk s'
                   in go rest (acc ++ found) s''
             in go ms [] st
          _ -> ([], st)

-- The JSON image of a value (§2.2) ------------------------------------------------------------------

-- | A value's json text image, charging a timezone unit per finite timestamptz rendered.
jsonImage :: Meter -> Value -> IO String
jsonImage m v = case vDatum v of
  DNull -> pure "null"
  DBool b -> pure (if b then "true" else "false")
  DInt n -> pure (show n)
  DDec d -> pure (decRender d)
  DFloat d
    | isNaN d -> pure "\"NaN\""
    | isInfinite d -> pure (if d > 0 then "\"Infinity\"" else "\"-Infinity\"")
    | otherwise -> pure (renderValue (mZone m) v)
  DText s -> pure (quoteJsonString s)
  DJson s -> pure s
  DJsonb j -> pure (renderJson j)
  DArray a -> arrayImage (arrDims a) (arrElems a)
  DRow fs -> do
    parts <- forM (zip (tFields (vType v)) fs) $ \(f, x) -> do
      img <- jsonImage m x
      pure (quoteJsonString (fieldName f) ++ ":" ++ img)
    pure ("{" ++ joinC "," parts ++ "}")
  _ -> quoteJsonString <$> datetimeText m v
  where
    arrayImage dims elems = case dims of
      [] -> pure "[]"
      [_] -> do
        parts <- mapM (jsonImage m) elems
        pure ("[" ++ joinC "," parts ++ "]")
      (_ : inner) -> do
        let size = product inner
            chunks = chunk size elems
        parts <- mapM (arrayImage inner) chunks
        pure ("[" ++ joinC "," parts ++ "]")

chunk :: Int -> [a] -> [[a]]
chunk _ [] = []
chunk n xs = take n xs : chunk n (drop n xs)

joinC :: String -> [String] -> String
joinC _ [] = ""
joinC sep (x : xs) = x ++ concatMap (sep ++) xs

-- | A datetime's XSD (ISO 8601) text, or another scalar's text output.
datetimeText :: Meter -> Value -> IO String
datetimeText m v = case vDatum v of
  DTs u | tKind (vType v) == KTimestamptz -> do
    let txt = renderValue (mZone m) v
    if txt `elem` ["infinity", "-infinity"]
      then pure txt
      else do
        chargeN m costTimezone
        guard m
        pure (isoTstz txt)
  DTs _ -> do
    let txt = renderValue (mZone m) v
    pure (if txt `elem` ["infinity", "-infinity"] then txt else tSep txt)
  DRange _ -> do
    when (rangeHasTstz (vType v)) $ chargeRangeZones m v
    pure (renderValue (mZone m) v)
  _ -> pure (renderValue (mZone m) v)
  where
    tSep s = case break (== ' ') s of
      (d, ' ' : rest) -> d ++ "T" ++ rest
      _ -> s
    isoTstz s =
      let (body, era) = if " BC" `isSuffixOf` s then (take (length s - 3) s, " BC") else (s, "")
          rev = reverse body
          (offRev, restRev) = break (`elem` ("+-" :: String)) rev
          off = reverse offRev
          sign = take 1 restRev
          base = reverse (drop 1 restRev)
          off' = if length off == 2 then off ++ ":00" else off
       in tSep base ++ sign ++ off' ++ era
    rangeHasTstz t = fmap tKind (tElement t) == Just KTimestamptz
    chargeRangeZones meter x = case vDatum x of
      DRange rg -> forM_ [b | Just b <- [rgLower rg, rgUpper rg]] $ \b -> case vDatum b of
        DTs u | u /= maxBound && u /= minBound -> chargeN meter costTimezone >> guard meter
        _ -> pure ()
      _ -> pure ()

-- | A value's jsonb image.
jsonbImage :: Meter -> Value -> IO Json
jsonbImage m v = case vDatum v of
  DNull -> pure JNull
  DBool b -> pure (JBool b)
  DInt n -> pure (JNumber (decFromInteger (toInteger n)))
  DDec d -> pure (JNumber d)
  DFloat d
    | isNaN d -> pure (JString "NaN")
    | isInfinite d -> pure (JString (if d > 0 then "Infinity" else "-Infinity"))
    | otherwise -> case decParse (renderValue (mZone m) v) of
        Right dec -> pure (JNumber (if decIsZero dec then decFromInteger 0 else dec))
        Left _ -> pure (JString (renderValue (mZone m) v))
  DText s -> pure (JString s)
  DJson s -> either throwIO (pure . canonicalJson) (parseJson True s)
  DJsonb j -> pure j
  DArray a -> arrayImage (arrDims a) (arrElems a)
  DRow fs -> do
    ms <- forM (zip (tFields (vType v)) fs) $ \(f, x) -> (,) (fieldName f) <$> jsonbImage m x
    pure (canonicalJson (JObject ms))
  _ -> JString <$> datetimeText m v
  where
    arrayImage dims elems = case dims of
      [] -> pure (JArray [])
      [_] -> JArray <$> mapM (jsonbImage m) elems
      (_ : inner) -> JArray <$> mapM (arrayImage inner) (chunk (product inner) elems)

-- | An object key's text (§2.2 "Object keys").
jsonbKeyText :: Meter -> Value -> IO String
jsonbKeyText m v = case vDatum v of
  DArray _ -> keyErr
  DRow _ -> keyErr
  DJson _ -> keyErr
  DJsonb _ -> keyErr
  DText s -> pure s
  DTs _ -> datetimeText m v
  DDate _ -> datetimeText m v
  _ -> pure (renderValue (mZone m) v)
  where
    keyErr = throwIO (sqlError "22023" "key value must be scalar, not array, composite, or json")

-- Functions ---------------------------------------------------------------------------------------------

-- | Resolve a json/jsonb function call, or Nothing.
jsonCall :: Resolver -> FuncCall -> IO (Maybe Expression)
jsonCall r f = case fName f of
  n | n `elem` ["jsonb_typeof", "json_typeof"] -> one n $ \m v -> pure $ case lexOf v of
        Nothing -> nullOf tText
        Just j -> vText (typeofJ j)
  n | n `elem` ["jsonb_array_length", "json_array_length"] -> one n $ \_ v -> case lexOf v of
        Just (JArray xs) -> pure (vInt tI32 (fromIntegral (length xs)))
        Just (JObject _) -> throwIO (sqlError "22023" "cannot get array length of a non-array")
        Just _ -> throwIO (sqlError "22023" "cannot get array length of a scalar")
        Nothing -> pure (nullOf tI32)
  "jsonb_pretty" -> do
    args <- jsonbArgs 1
    pure . Just $ call tJsonb' args $ \m [v] -> do
      let out = prettyJson (jsonOf v)
      scalarInput m (payload v)
      guard m
      -- an amplifier (indentation grows with depth): the rendering's exact size is charged and
      -- reserved against max_scalar_bytes (54P04)
      scalarOutput m (fromIntegral (utf8Length out))
      guard m
      pure (vText out)
  n | n `elem` ["jsonb_strip_nulls", "json_strip_nulls"] -> do
    when (length (fArgs f) `notElem` [1, 2]) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
    d <- resolve r (head (fArgs f)) (Just (if n == "jsonb_strip_nulls" then tJsonb else tJson))
    flag <- forM (drop 1 (fArgs f)) $ \a -> resolve r a (Just tBool)
    let rt = if n == "jsonb_strip_nulls" then tJsonb else tJson
    pure . Just $ call rt (d : flag) $ \_ vs -> do
      let inArrays = case drop 1 vs of
            (b : _) -> boolOf b
            [] -> False
      case vDatum (head vs) of
        DJsonb j -> pure (vJsonb (stripNulls inArrays j))
        DJson t -> case parseJson True t of
          Right j -> pure (vJson (renderCompact (stripNulls inArrays j)))
          Left e -> throwIO e
        _ -> pure (head vs)
  n | n `elem` ["to_json", "to_jsonb"] -> do
    when (length (fArgs f) /= 1) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
    -- an `any` slot fixes no type: a bare parameter there stays untyped (functions.md §9.1)
    case head (fArgs f) of
      Param i -> forM_ (rMeter r) (`markFreeParam` i)
      _ -> pure ()
    a <- resolve r (head (fArgs f)) Nothing
    a' <- if tKind (exType a) == KUnknown then resolve r (head (fArgs f)) (Just tText) else pure a
    pure . Just $ growthCall (if n == "to_json" then tJson else tJsonb) [a'] $ \m [v] -> do
      out <- if n == "to_json" then vJson <$> jsonImage m v else vJsonb <$> jsonbImage m v
      -- an array of documents nests them one level deeper (json.md §6.4)
      out <$ throwR (checkValueDepth out)
  "array_to_json" -> do
    -- a string literal pretty flag reads as boolean input (22P02 when malformed)
    args <- mapM (\(i, a) -> if i == (1 :: Int) && isStringLit a then resolve r (Cast a (TypeName "bool" (-1) (-1) 0 0 [])) Nothing else resolve r a (if i == (1 :: Int) then Just tBool else Nothing)) (zip [0 ..] (fArgs f))
    when (null args || length args > 2) $ throwIO (undefinedFunction "function array_to_json does not exist")
    when (length args == 2 && tKind (exType (args !! 1)) `notElem` [KBool, KUnknown]) $
      throwIO (undefinedFunction ("function array_to_json(" ++ typeName (exType (head args)) ++ ", " ++ typeName (exType (args !! 1)) ++ ") does not exist"))
    unless (tKind (exType (head args)) `elem` [KArray, KUnknown]) $ throwIO (undefinedFunction ("function array_to_json(" ++ typeName (exType (head args)) ++ ") does not exist"))
    pure . Just $ growthCall tJson args $ \m vs -> do
      let pretty = length vs > 1 && boolOf (vs !! 1)
      txt <- jsonImage m (head vs)
      let out = vJson (if pretty then prettyTop txt (head vs) else txt)
      out <$ throwR (checkValueDepth out)
  "row_to_json" -> do
    case fArgs f of
      (a : _) | isStringLit a -> throwIO (featureNotSupported "input of anonymous composite types is not implemented")
      _ -> pure ()
    args <- mapM (\(i, a) -> if i == (1 :: Int) && isStringLit a then resolve r (Cast a (TypeName "bool" (-1) (-1) 0 0 [])) Nothing else resolve r a (if i == (1 :: Int) then Just tBool else Nothing)) (zip [0 ..] (fArgs f))
    when (null args || length args > 2) $ throwIO (undefinedFunction "function row_to_json does not exist")
    unless (tKind (exType (head args)) `elem` [KComposite, KRecord, KUnknown]) $ throwIO (undefinedFunction ("function row_to_json(" ++ typeName (exType (head args)) ++ ") does not exist"))
    forM_ (drop 1 args) $ \b -> unless (tKind (exType b) `elem` [KBool, KUnknown]) $ throwIO (undefinedFunction "function row_to_json does not exist")
    pure . Just $ growthCall tJson args $ \m vs -> do
      let pretty = length vs > 1 && boolOf (vs !! 1)
      if pretty
        then do
          parts <- forM (zip (tFields (vType (head vs))) (rowOf (head vs))) $ \(fl, x) -> do
            img <- jsonImage m x
            pure (quoteJsonString (fieldName fl) ++ ":" ++ img)
          pure (vJson ("{" ++ joinC ",\n " parts ++ "}"))
        else vJson <$> jsonImage m (head vs)
  n | n `elem` ["json_build_array", "jsonb_build_array", "json_build_object", "jsonb_build_object"], [a] <- fArgs f, Unary "variadic" x <- unwrap a -> do
    arr <- resolve r x Nothing
    unless (tKind (exType arr) `elem` [KArray, KUnknown]) $ throwIO (typeMismatch "VARIADIC argument must be an array")
    let isArray = n `elem` ["json_build_array", "jsonb_build_array"]
        jsonb = take 5 n == "jsonb"
        rt = if jsonb then tJsonb else tJson
    pure . Just . (\e -> e {exNode = NCall n [arr]}) . mkExpr rt $ \m -> do
      operation m
      av <- exRun arr m
      if isNull av
        then pure (nullOf rt)
        else do
          let vs = case vDatum av of
                DArray xs -> arrElems xs
                _ -> []
          chargeN m (fromIntegral (length vs) * costOperatorEval)
          out <-
            if isArray
              then if jsonb then vJsonb . JArray <$> mapM (jsonbImage m) vs else (\ps -> vJson ("[" ++ joinC ", " ps ++ "]")) <$> mapM (jsonImage m) vs
              else do
                when (odd (length vs)) $ throwIO (sqlError "22023" "argument list must have even number of elements")
                let pairs = pairUp vs
                if jsonb
                  then do
                    ms <- forM (zip [0 :: Int ..] pairs) $ \(i, (k, v)) -> do
                      when (isNull k) $ throwIO (sqlError "22023" ("argument " ++ show (2 * i + 1) ++ ": key must not be null"))
                      (,) <$> jsonbKeyText m k <*> jsonbImage m v
                    pure (vJsonb (canonicalJson (JObject ms)))
                  else do
                    parts <- forM pairs $ \(k, v) -> do
                      when (isNull k) $ throwIO (sqlError "22004" "null value not allowed for object key")
                      kt <- jsonbKeyText m k
                      img <- jsonImage m v
                      pure (quoteJsonString kt ++ " : " ++ img)
                    pure (vJson ("{" ++ joinC ", " parts ++ "}"))
          unless (exConstant arr) $ scalarInput m (payload out) >> guard m
          pure out
  n | n `elem` ["json_build_array", "jsonb_build_array"] -> do
    args <- mapM (\a -> resolve r a Nothing >>= textUnknown a) (fArgs f)
    pure . Just $ builder (if n == "json_build_array" then tJson else tJsonb) args $ \m vs ->
      if n == "json_build_array"
        then do
          parts <- mapM (jsonImage m) vs
          pure (vJson ("[" ++ joinC ", " parts ++ "]"))
        else vJsonb . JArray <$> mapM (jsonbImage m) vs
  n | n `elem` ["json_build_object", "jsonb_build_object"] -> do
    args <- mapM (\a -> resolve r a Nothing >>= textUnknown a) (fArgs f)
    when (odd (length args)) $ throwIO (sqlError "22023" "argument list must have even number of elements")
    pure . Just $ builder (if n == "json_build_object" then tJson else tJsonb) args $ \m vs -> do
      let pairs = pairUp vs
      if n == "json_build_object"
        then do
          parts <- forM (zip [0 :: Int ..] pairs) $ \(i, (k, v)) -> do
            when (isNull k) $ throwIO (sqlError "22004" "null value not allowed for object key")
            kt <- jsonbKeyText m k
            img <- jsonImage m v
            pure (quoteJsonString kt ++ " : " ++ img)
          pure (vJson ("{" ++ joinC ", " parts ++ "}"))
        else do
          ms <- forM (zip [0 :: Int ..] pairs) $ \(i, (k, v)) -> do
            when (isNull k) $ throwIO (sqlError "22023" ("argument " ++ show (2 * i + 1) ++ ": key must not be null"))
            kt <- jsonbKeyText m k
            jv <- jsonbImage m v
            pure (kt, jv)
          pure (vJsonb (canonicalJson (JObject ms)))
  n | n `elem` ["json_object", "jsonb_object"] -> do
    args <- mapM (\a -> resolve r a (Just (tArray tText))) (fArgs f)
    when (null args || length args > 2) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
    forM_ args $ \a -> unless (tKind (exType a) == KArray && fmap tKind (tElement (exType a)) == Just KText) $ throwIO (undefinedFunction ("function " ++ n ++ "(" ++ typeName (exType a) ++ ") does not exist"))
    pure . Just $ growthCall (if n == "json_object" then tJson else tJsonb) args $ \m vs -> do
      pairs <- objectPairs vs
      chargeN m (fromIntegral (length pairs) * costOperatorEval)
      if n == "json_object"
        then pure (vJson ("{" ++ joinC ", " [quoteJsonString k ++ " : " ++ maybe "null" quoteJsonString v | (k, v) <- pairs] ++ "}"))
        else pure (vJsonb (canonicalJson (JObject [(k, maybe JNull JString v) | (k, v) <- pairs])))
  n | n `elem` ["jsonb_set", "jsonb_insert", "jsonb_set_lax"] -> pathMutator n
  _ -> pure Nothing
  where
    tJsonb' = tText
    docOf v = case vDatum v of
      DJsonb j -> Just j
      DJson t -> either (const Nothing) Just (parseJson True t)
      _ -> Nothing
    -- json_typeof / json_array_length only lex (json.md §4.2)
    lexOf v = case vDatum v of
      DJson t -> either (const Nothing) Just (parseJson False t)
      _ -> docOf v
    typeofJ = \case
      JNull -> "null"
      JBool _ -> "boolean"
      JNumber _ -> "number"
      JString _ -> "string"
      JArray _ -> "array"
      JObject _ -> "object"
    one n k = do
      when (length (fArgs f) /= 1) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
      let want = if take 5 n == "jsonb" then tJsonb else tJson
      a <- resolve r (head (fArgs f)) (Just want)
      unless (tKind (exType a) == tKind want) $ throwIO (undefinedFunction ("function " ++ n ++ "(" ++ typeName (exType a) ++ ") does not exist"))
      let rt = if n `elem` ["jsonb_array_length", "json_array_length"] then tI32 else tText
      pure . Just $ call rt [a] (\m [v] -> k m v)
    jsonbArgs n = do
      when (length (fArgs f) /= n) $ throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))
      mapM (\a -> resolve r a (Just tJsonb)) (fArgs f)
    textUnknown a e = if tKind (exType e) == KUnknown && not (isNullLitE a) then resolve r a (Just tText) else pure e
    pairUp (k : v : rest) = (k, v) : pairUp rest
    pairUp _ = []
    -- STRICT call: one operator_eval, NULL in → NULL out
    call rt args k = (mkExpr rt $ \m -> do
        operation m
        vs <- mapM (\e -> exRun e m) args
        if any isNull vs then pure (nullOf rt) else k m vs) {exNode = NCall (fName f) args}
    growthCall rt args k =
      let allConst = all exConstant args
       in (mkExpr rt $ \m -> do
             operation m
             vs <- mapM (\e -> exRun e m) args
             if any isNull vs
               then pure (nullOf rt)
               else do
                 out <- k m vs
                 checkDepth out
                 unless allConst $ scalarInput m (payload out) >> guard m
                 pure out) {exNode = NCall (fName f) args}
    -- a builder: one operator_eval for the call plus one per argument value; not STRICT
    builder rt args k =
      let allConst = all exConstant args
       in (mkExpr rt $ \m -> do
             operation m
             vs <- mapM (\e -> exRun e m) args
             chargeN m (fromIntegral (length vs) * costOperatorEval)
             out <- k m vs
             checkDepth out
             unless allConst $ scalarInput m (payload out) >> guard m
             pure out) {exNode = NCall (fName f) args}
    checkDepth out = throwR (checkValueDepth out)
    objectPairs vs = case vs of
      [a] -> case vDatum a of
        DArray arr -> case arrDims arr of
          [] -> pure []
          [n]
            | odd n -> throwIO (sqlError "2202E" "array must have even number of elements")
            | otherwise -> do
                let es = arrElems arr
                ks <- mapM keyOfElem [es !! i | i <- [0, 2 .. n - 1]]
                pure (zip ks [valOf (es !! i) | i <- [1, 3 .. n - 1]])
          [_, 2] -> do
            let es = arrElems arr
            ks <- mapM keyOfElem [es !! i | i <- [0, 2 .. length es - 1]]
            pure (zip ks [valOf (es !! i) | i <- [1, 3 .. length es - 1]])
          [_, _] -> throwIO (sqlError "2202E" "array must have two columns")
          _ -> throwIO (sqlError "2202E" "wrong number of array subscripts")
        _ -> pure []
      [ka, va] -> case (vDatum ka, vDatum va) of
        (DArray karr, DArray varr) -> do
          let kd = arrDims karr
              vd = arrDims varr
          when (length kd > 1 || length vd > 1) $ throwIO (sqlError "2202E" "wrong number of array subscripts")
          when (kd /= vd && not (null kd && null vd)) $ throwIO (sqlError "2202E" "mismatched array dimensions")
          ks <- mapM keyOfElem (arrElems karr)
          pure (zip ks (map valOf (arrElems varr)))
        _ -> pure []
      _ -> pure []
    keyOfElem e = if isNull e then throwIO (sqlError "22004" "null value not allowed for object key") else pure (textOf e)
    valOf e = if isNull e then Nothing else Just (textOf e)
    pathMutator n = do
      (posArgs, named) <- splitNamed (fArgs f)
      let names = case n of
            "jsonb_insert" -> ["jsonb_in", "path", "replacement", "insert_after"]
            "jsonb_set_lax" -> ["jsonb_in", "path", "replacement", "create_if_missing", "null_value_treatment"]
            _ -> ["jsonb_in", "path", "replacement", "create_if_missing"]
          types = [tJsonb, tArray tText, tJsonb, tBool, tText]
      slots <- placeArgs n names posArgs named
      when (any isNothing (take 3 slots)) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
      es <- forM (zip3 [0 :: Int ..] slots types) $ \(_, s, t) -> forM s (\a -> resolve r a (Just t))
      let [target, path, repl] = map (fromMaybe (constExpr (nullOf tJsonb))) (take 3 es)
          flag = case drop 3 es of
            (Just e : _) -> e
            _ -> constExpr (vBool (n /= "jsonb_insert"))
          treatment = case drop 4 es of
            (Just e : _) -> e
            _ -> constExpr (vText "use_json_null")
      unless (isJsonbT (exType target) && tKind (exType path) == KArray && isJsonbT (exType repl) && tKind (exType flag) == KBool) $
        throwIO (undefinedFunction ("function " ++ n ++ "(" ++ joinC ", " (map (typeName . exType) [target, path, repl, flag]) ++ ") does not exist"))
      let args = [target, path, repl, flag] ++ [treatment | n == "jsonb_set_lax"]
          allConst = all exConstant args
      pure . Just . (\e -> e {exNode = NCall n args}) . mkExpr tJsonb $ \m -> do
        operation m
        [tv, pv, rv, fv] <- mapM (\e -> exRun e m) (take 4 args)
        tr <- if n == "jsonb_set_lax" then exRun treatment m else pure (vText "")
        let doSet repl' = do
              when (arrayDims pv > 1) $ throwIO (sqlError "2202E" "wrong number of array subscripts")
              out <- walkPath (if n == "jsonb_insert" then PmInsert repl' (boolOf fv) else PmSet repl' (boolOf fv)) (jsonOf tv) (pathOf pv)
              let res = canonicalJson out
              throwR (checkJsonDepth res)
              let v = vJsonb res
              unless allConst $ scalarInput m (payload v) >> guard m
              pure v
        if n == "jsonb_set_lax"
          then
            if isNull tv || isNull pv || isNull fv
              then pure (nullOf tJsonb)
              else do
                when (isNull tr) $ throwIO treatmentErr
                if not (isNull rv)
                  then doSet (jsonOf rv)
                  else case textOf tr of
                    "use_json_null" -> doSet JNull
                    "delete_key" -> do
                      when (arrayDims pv > 1) $ throwIO (sqlError "2202E" "wrong number of array subscripts")
                      vJsonb . canonicalJson <$> walkPath PmDelete (jsonOf tv) (pathOf pv)
                    "return_target" -> pure tv
                    "raise_exception" -> throwIO (sqlError "22004" "JSON value must not be null")
                    _ -> throwIO treatmentErr
          else if any isNull [tv, pv, rv, fv] then pure (nullOf tJsonb) else doSet (jsonOf rv)
    treatmentErr = sqlError "22023" "null_value_treatment must be \"delete_key\", \"return_target\", \"use_json_null\", or \"raise_exception\""
    splitNamed as = pure ([a | a <- as, not (isNamedA a)], [(nm, e) | NamedArg nm e <- as])
    isNamedA (NamedArg _ _) = True
    isNamedA _ = False
    placeArgs n names pos named = do
      when (length pos > length names) $ throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
      let base = map Just pos ++ replicate (length names - length pos) Nothing
      foldM' base named $ \acc (nm, e) -> case lookup nm (zip names [0 ..]) of
        Nothing -> throwIO (undefinedFunction ("function " ++ n ++ " does not exist"))
        Just i -> do
          when (isJust (acc !! i)) $ throwIO (syntaxError "argument supplied more than once")
          pure (take i acc ++ [Just e] ++ drop (i + 1) acc)
    foldM' z xs g = foldr (\x k acc -> g acc x >>= k) pure xs z

stripNulls :: Bool -> Json -> Json
stripNulls inArrays = \case
  JObject ms -> JObject [(k, stripNulls inArrays v) | (k, v) <- ms, not (isJNull v)]
  JArray xs -> JArray [stripNulls inArrays x | x <- xs, not (inArrays && isJNull x)]
  j -> j
  where
    isJNull JNull = True
    isJNull _ = False

-- | A json document's compact text (json_strip_nulls keeps PG's compact json form).
renderCompact :: Json -> String
renderCompact = \case
  JArray xs -> "[" ++ joinC "," (map renderCompact xs) ++ "]"
  JObject ms -> "{" ++ joinC "," [quoteJsonString k ++ ":" ++ renderCompact v | (k, v) <- ms] ++ "}"
  j -> renderJson j

-- | jsonb_pretty: 4-space indentation.
prettyJson :: Json -> String
prettyJson = go 0
  where
    pad d = replicate (4 * d) ' '
    -- an empty container opens and closes on its own lines (PostgreSQL's jsonb_pretty)
    go d = \case
      JArray [] -> "[\n" ++ pad d ++ "]"
      JObject [] -> "{\n" ++ pad d ++ "}"
      JArray xs -> "[\n" ++ joinC ",\n" [pad (d + 1) ++ go (d + 1) x | x <- xs] ++ "\n" ++ pad d ++ "]"
      JObject ms -> "{\n" ++ joinC ",\n" [pad (d + 1) ++ quoteJsonString k ++ ": " ++ go (d + 1) v | (k, v) <- ms] ++ "\n" ++ pad d ++ "}"
      j -> renderJson j

-- | array_to_json(…, true): the outermost dimension's items separated by ",\n ".
prettyTop :: String -> Value -> String
prettyTop txt v = case vDatum v of
  DArray a | not (null (arrDims a)) ->
    let items = splitTop (drop 1 (take (length txt - 1) txt))
     in "[" ++ joinC ",\n " items ++ "]"
  _ -> txt
  where
    splitTop s = go 0 False False "" s
    go :: Int -> Bool -> Bool -> String -> String -> [String]
    go _ _ _ acc [] = [reverse acc | not (null acc)]
    go depth inStr esc acc (c : cs)
      | inStr = go depth (not (c == '"' && not esc)) (c == '\\' && not esc) (c : acc) cs
      | c == '"' = go depth True False (c : acc) cs
      | c `elem` ("[{" :: String) = go (depth + 1) False False (c : acc) cs
      | c `elem` ("]}" :: String) = go (depth - 1) False False (c : acc) cs
      | c == ',' && depth == 0 = reverse acc : go depth False False "" cs
      | otherwise = go depth False False (c : acc) cs

_unusedJ :: (Int64, M.Map Int Int, [Int] -> [Int] -> IO [Int])
_unusedJ = (0, M.empty, zipWithM (\a b -> pure (a + b)))

_unusedJ2 :: Value -> IO Value
_unusedJ2 v = castValue Nothing v tText
