-- | The SQL/JSON standard syntax (spec/design/json-sql-functions.md §5): the query functions
-- JSON_EXISTS / JSON_VALUE / JSON_QUERY with PASSING, RETURNING, WRAPPER and the ON EMPTY / ON ERROR
-- behaviors (DEFAULT included), and the constructors JSON(), JSON_SCALAR() and JSON_SERIALIZE().
module Jed.SqlJson
  ( jsonSqlCall
  , JsonBind (..)
  , resolvePassing
  , passingItems
  , ResolvedBehavior (..)
  , resolveBehavior
  , applyBehavior
  , coerceJsonItem
  , contextJson
  , isSqlJsonError
  , jsonColumnValue
  ) where

import Control.Exception (catch, throwIO)
import Control.Monad (forM, unless, when)
import Data.Char (toUpper)
import Data.Int (Int64)
import Data.List (intercalate, isPrefixOf)
import Data.Maybe (fromMaybe, isJust)
import Jed.Ast hiding (Item)
import Jed.Casts (castValue, literalValue, throwR)
import Jed.AstUtil (children)
import Jed.Decimal (Decimal (..), decFromInteger)
import Jed.Error
import Jed.Expr
import Jed.Gen.Costs
import Jed.JsonCore (parseJson, checkJsonDepth)
import Jed.JsonFns (jsonbImage)
import Jed.JsonPathEval (Item (..), PathRun (..), chargeCompile, runPath)
import Jed.JsonTypes
import Jed.Meter
import Jed.Payload (payload)
import Jed.Render (renderJson)
import Jed.Resolve (resolve, resolveType)
import Jed.Types
import Jed.Utf8 (decode)
import Jed.Value
import Jed.Verbose (quoteExplain, spell)
import Jed.JsonPath (renderPath)
import qualified Data.ByteString as B

-- | A resolved PASSING value: how its value becomes a jsonpath item (§5.4).
data JsonBind = BindItem Expression | BindJsonb Expression | BindBytea Expression

data ResolvedBehavior = ResolvedBehavior {rbKind :: String, rbDefault :: Maybe Expression}

isSqlJsonError :: SqlError -> Bool
isSqlJsonError e = "22" `isPrefixOf` errCode e

jsonSqlCall :: Resolver -> JsonSqlCall -> IO Expression
jsonSqlCall r j = case jsKind j of
  "json" -> jsonCtor r j
  "json_scalar" -> resolve r (call "to_json" [jsContext j]) Nothing
  "json_serialize" -> jsonSerialize r j
  _ -> queryFn r j

-- | JSON(text [WITH UNIQUE KEYS]): the verbatim text as `json`, validated (22P02), duplicate keys 22030.
jsonCtor :: Resolver -> JsonSqlCall -> IO Expression
jsonCtor r j = do
  op <- resolve r (jsContext j) (Just tText)
  unless (tKind (exType op) `elem` [KText, KUnknown]) $
    throwIO (sqlError "42804" ("cannot use type " ++ typeName (exType op) ++ " as JSON() input"))
  pure . mkExpr tJson $ \m -> do
    operation m
    v <- exRun op m
    if isNull v
      then pure (nullOf tJson)
      else do
        let t = textOfV v
        j0 <- throwR (parseJson False t)
        -- UNIQUE KEYS reads the keys, so it de-escapes the document (json.md §4.2)
        when (jsUnique j) $ throwR (parseJson True t) >> pure ()
        when (jsUnique j && hasDuplicateKeys t) $ throwIO (sqlError "22030" "duplicate JSON object key value")
        let _ = j0
        pure (vJson t)
  where
    textOfV v = case vDatum v of
      DText s -> s
      _ -> ""

-- | Whether some object in the JSON text has a repeated key (before canonical de-duplication).
hasDuplicateKeys :: String -> Bool
hasDuplicateKeys t = either (const False) dup (parseJson True t)
  where
    dup j = case j of
      JObject ms -> let ks = map fst ms in hasDup ks || any (dup . snd) ms
      JArray xs -> any dup xs
      _ -> False
    hasDup ks = case ks of
      [] -> False
      (k : rest) -> k `elem` rest || hasDup rest

-- | JSON_SERIALIZE(json|jsonb [RETURNING text]): the value's text.
jsonSerialize :: Resolver -> JsonSqlCall -> IO Expression
jsonSerialize r j = do
  op <- resolve r (jsContext j) Nothing
  unless (tKind (exType op) `elem` [KJson, KJsonb, KUnknown, KText]) $
    throwIO (undefinedFunction ("function json_serialize(" ++ typeName (exType op) ++ ") does not exist"))
  rt <- maybe (pure tText) (resolveType r) (jsReturning j)
  pure . mkExpr rt $ \m -> do
    operation m
    v <- exRun op m
    if isNull v
      then pure (nullOf rt)
      else do
        let t = case vDatum v of
              DJsonb x -> renderJson x
              DJson s -> s
              DText s -> s
              _ -> ""
        out <- if tKind rt == KText then pure (vText t) else castValue Nothing (vText t) rt
        -- a growth kernel (cost.md §3)
        unless (exConstant op) $ scalarInput m (payload out) >> guard m
        pure out

-- | JSON_EXISTS / JSON_VALUE / JSON_QUERY.
queryFn :: Resolver -> JsonSqlCall -> IO Expression
queryFn r j = do
  let kind = jsKind j
  ctx <- resolve r (jsContext j) (Just tJsonb)
  unless (tKind (exType ctx) `elem` [KJsonb, KJson, KText, KUnknown]) $
    throwIO (sqlError "42804" ("the context item of a SQL/JSON query function must be json/jsonb/text, not " ++ typeName (exType ctx)))
  jp <- do
    v <- literalValue Nothing (fromMaybe "" (jsPath j)) tJsonpath
    case vDatum v of
      DJsonpath p -> pure p
      _ -> throwIO (sqlError "42804" "the path of a SQL/JSON query function must be a jsonpath")
  when (jsOmitQuotes j) $ throwIO (featureNotSupported "JSON_QUERY OMIT QUOTES is not supported yet")
  rt <- case (kind, jsReturning j) of
    ("json_exists", _) -> pure tBool
    ("json_value", Nothing) -> pure tText
    (_, Nothing) -> pure tJsonb
    (_, Just tn) -> resolveType r tn
  when (kind == "json_query" && tKind rt `notElem` [KJson, KJsonb]) $
    throwIO (featureNotSupported "JSON_QUERY RETURNING a non-json type is not supported yet")
  binds <- resolvePassing r (jsPassing j)
  onEmpty <- resolveBehavior r (jsOnEmpty j) "null" rt (jsReturning j)
  onError <- resolveBehavior r (jsOnError j) (if kind == "json_exists" then "false" else "null") rt (jsReturning j)
  let names = map jpName (jsPassing j)
      constant = all exConstant (ctx : map bindExpr binds)
      -- EXPLAIN VERBOSE (explain.md §5): the resolved RETURNING type, wrapper/quotes, and ON
      -- EMPTY / ON ERROR behaviors, semantic defaults included
      beh b = maybe (behWord (map toLowerC (rbKind b))) (\e -> "default " ++ spell e) (rbDefault b)
      behWord k = case k of
        "object" -> "empty object"
        "array" -> "empty array"
        _ -> k
      toLowerC c = if c >= 'A' && c <= 'Z' then toEnum (fromEnum c + 32) else c
      bindSpell b = case b of
        _ -> spell (bindExpr b)
      ident n = if not (null n) && all (\c -> (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') n && not (head n >= '0' && head n <= '9') then n else "\"" ++ concatMap (\c -> if c == '"' then "\"\"" else [c]) n ++ "\""
      passingS = if null binds then "" else " passing " ++ intercalate ", " [bindSpell b ++ " as " ++ ident n | (b, n) <- zip binds names]
      wrapperS = case jsWrapper j of
        "unconditional" -> "with unconditional array wrapper"
        "conditional" -> "with conditional array wrapper"
        _ -> "without array wrapper"
      tailS = case kind of
        "json_exists" -> " " ++ beh onError ++ " on error"
        "json_value" -> " returning " ++ typeName rt ++ " " ++ beh onEmpty ++ " on empty " ++ beh onError ++ " on error"
        _ -> " returning " ++ typeName rt ++ " " ++ wrapperS ++ (if jsOmitQuotes j then " omit quotes on scalar string" else " keep quotes on scalar string") ++ " " ++ beh onEmpty ++ " on empty " ++ beh onError ++ " on error"
      spelled = kind ++ "(" ++ spell ctx ++ ", " ++ quoteExplain (renderPath jp) ++ passingS ++ tailS ++ ")"
  pure . (\e -> e {exSpell = Just spelled}) . mkExpr rt $ \m -> do
    operation m
    cv <- exRun ctx m
    if isNull cv
      then pure (nullOf rt)
      else do
        doc <- contextJson cv
        chargeCompile m jp
        items <- passingItems m binds
        let vars = varLookup (zip names items)
        (res, seqItems) <- runPath m jp doc (PathRun False (kind == "json_exists") (length binds + 1) vars)
        case res of
          Left er
            | isSqlJsonError er -> applyBehavior m onError "ERROR" er rt
            | otherwise -> throwIO er
          Right _ -> do
            chargeN m (fromIntegral (length seqItems) * costOperatorEval)
            guard m
            result m kind seqItems rt (jsWrapper j) onEmpty onError constant

bindExpr :: JsonBind -> Expression
bindExpr b = case b of
  BindItem e -> e
  BindJsonb e -> e
  BindBytea e -> e

-- | Variable lookup: the first binding of a name wins; each value is base object i (1-based).
varLookup :: [(Name, Json)] -> String -> Maybe Item
varLookup binds name = case [(i, v) | (i, (n, v)) <- zip [1 ..] binds, n == name] of
  ((i, v) : _) -> Just (Item v i 0)
  [] -> Nothing

-- | A JSON_TABLE regular column's value over its path's items (never a constant operand).
jsonColumnValue :: Meter -> String -> [Json] -> SqlType -> String -> ResolvedBehavior -> ResolvedBehavior -> IO Value
jsonColumnValue m kind items rt wrapper oe oer = result m kind items rt wrapper oe oer False

result :: Meter -> String -> [Json] -> SqlType -> String -> ResolvedBehavior -> ResolvedBehavior -> Bool -> IO Value
result m kind items rt wrapper onEmpty onError constant = case kind of
  "json_exists" -> pure (vBool (not (null items)))
  "json_value" -> case items of
    [] -> applyBehavior m onEmpty "EMPTY" (sqlError "22035" "no SQL/JSON item") rt
    [item] | isContainer item -> applyBehavior m onError "ERROR" (sqlError "2203F" "JSON path expression in JSON_VALUE should return singleton scalar item") rt
    [item] -> coerceJsonItem m item rt `catch` \e -> if isSqlJsonError e then applyBehavior m onError "ERROR" e rt else throwIO e
    _ -> applyBehavior m onError "ERROR" (sqlError "22034" "JSON path expression in JSON_VALUE should return singleton scalar item") rt
  _ -> do
    let wrapped = wrapper == "unconditional" || (wrapper == "conditional" && length items /= 1)
    node <- case (wrapper, items) of
      ("unconditional", _) -> Right (JArray items) <$ either throwIO pure (checkJsonDepth (JArray items))
      ("conditional", [x]) -> pure (Right x)
      ("conditional", _) -> Right (JArray items) <$ either throwIO pure (checkJsonDepth (JArray items))
      (_, []) -> Left <$> applyBehavior m onEmpty "EMPTY" (sqlError "22035" "no SQL/JSON item") rt
      (_, [x]) -> pure (Right x)
      _ -> Left <$> applyBehavior m onError "ERROR" (sqlError "22034" "JSON path expression in JSON_QUERY should return singleton item without wrapper") rt
    case node of
      Left v -> pure v
      Right n -> do
        out <- coerceJsonItem m n rt
        when (wrapped && not constant && not (isNull out)) $ scalarInput m (payload out) >> guard m
        pure out
  where
    isContainer x = case x of
      JArray _ -> True
      JObject _ -> True
      _ -> False

-- | A JSON item as the RETURNING type: jsonb embeds, json its canonical text, any other type the
-- item's `->>`-style text through the literal input path (a JSON null is SQL NULL).
coerceJsonItem :: Meter -> Json -> SqlType -> IO Value
coerceJsonItem m item rt = case tKind rt of
  KJsonb -> pure (Value rt (DJsonb item))
  KJson -> pure (Value rt (DJson (renderJson item)))
  KComposite -> throwIO (featureNotSupported "a composite/array record column is not supported yet")
  KArray -> throwIO (featureNotSupported "a composite/array record column is not supported yet")
  _ -> case item of
    JNull -> pure (nullOf rt)
    JString s -> lit s
    JBool b -> lit (if b then "true" else "false")
    JNumber _ -> lit (renderJson item)
    _ -> lit (renderJson item)
  where
    lit s = unmetered m (literalValue (Just m) s rt)

-- | Apply an ON EMPTY / ON ERROR behavior (the underlying error is raised by ERROR).
applyBehavior :: Meter -> ResolvedBehavior -> String -> SqlError -> SqlType -> IO Value
applyBehavior m b clause underlying rt = case rbKind b of
  "default" -> case rbDefault b of
    Nothing -> pure (nullOf rt)
    Just e -> do
      v <- exRun e m
      case vDatum v of
        DJsonb item | tKind rt /= KJsonb ->
          coerceJsonItem m item rt `catch` \er ->
            if isSqlJsonError er
              then throwIO (sqlError "42804" ("could not coerce ON " ++ clause ++ " expression (DEFAULT) to the RETURNING type"))
              else throwIO er
        _ -> pure v
  "error" -> throwIO underlying
  "true" -> pure (vBool True)
  "false" -> pure (vBool False)
  "array" -> coerceJsonItem m (JArray []) rt
  "object" -> coerceJsonItem m (JObject []) rt
  _ -> pure (nullOf rt)

-- | Resolve an ON EMPTY / ON ERROR clause (§5.3, PostgreSQL's transformJsonBehavior).
resolveBehavior :: Resolver -> Maybe JsonBehavior -> String -> SqlType -> Maybe TypeName -> IO ResolvedBehavior
resolveBehavior r clause fallback rt rtName = case clause of
  Nothing -> pure (ResolvedBehavior fallback Nothing)
  Just (JsonBehavior k Nothing) -> pure (ResolvedBehavior k Nothing)
  Just (JsonBehavior k (Just ex)) -> do
    unless (shapeOk ex) $ throwIO (sqlError "42804" "can only specify a constant, non-aggregate function, or operator expression for DEFAULT")
    when (hasColumn ex) $ throwIO (sqlError "42804" "DEFAULT expression must not contain column references")
    when (hasSubquery ex) $ throwIO (featureNotSupported "cannot use subquery in DEFAULT expression")
    when (hasParam ex) $ throwIO (sqlError "42P02" "there is no parameter $1")
    e <- resolve r ex (Just rt)
    let t = exType e
    e' <-
      if tKind t `elem` [KUnknown, KJsonb] || t == rt || isNullLit ex
        then pure e
        else
          if tKind t == KBool && tKind rt /= KI32
            then pure (mkExpr tJsonb (\m -> exRun e m >>= \v -> if isNull v then pure (nullOf tJsonb) else Value tJsonb . DJsonb <$> jsonbImage m v)) {exConstant = exConstant e}
            else
              resolve r (Cast ex (fromMaybe (TypeName (typeName rt) (-1) (-1) 0 0 []) rtName)) Nothing `catch` \er ->
                if errCode er `elem` ["42804", "0A000", "42846"]
                  then throwIO (sqlError "42846" ("cannot cast behavior expression of type " ++ typeName t ++ " to " ++ typeName rt))
                  else throwIO er
    pure (ResolvedBehavior k (Just e'))
  where
    shapeOk ex = case ex of
      Lit _ _ -> True
      Call _ -> True
      Binary op _ _ -> op `notElem` ["and", "or"]
      Unary op _ -> op `notElem` ["not", "is null", "is not null"]
      Cast x _ -> shapeOk x
      Collate x _ -> shapeOk x
      Paren x -> shapeOk x
      _ -> False
    subExprs x = x : concatMap subExprs (children x)
    hasColumn ex = any isCol (subExprs ex)
    isCol x = case x of
      ColName _ -> True
      _ -> False
    hasSubquery ex = any isSub (subExprs ex)
    isSub x = case x of
      Subquery _ -> True
      Exists _ -> True
      _ -> False
    hasParam ex = any isParam (subExprs ex)
    isParam x = case x of
      Param _ -> True
      _ -> False
    isNullLit x = case x of
      Lit LWord "null" -> True
      _ -> False

-- | Resolve a PASSING clause (§5.4, PostgreSQL's transformJsonPassingArgs).
resolvePassing :: Resolver -> [JsonPassing] -> IO [JsonBind]
resolvePassing r ps = forM ps $ \p -> do
  let hint = case jpValue p of
        Lit LString _ -> Just tText
        Param _ -> Just tText
        _ -> Nothing
  e <- resolve r (jpValue p) hint
  let t = exType e
      asJsonb x = x {exSpell = Just ("cast(" ++ spell e ++ " as jsonb)")}
      toJsonb = asJsonb (mkExpr tJsonb (\m -> exRun e m >>= \v -> if isNull v then pure (nullOf tJsonb) else Value tJsonb . DJsonb <$> jsonbImage m v))
  case jpEncoding p of
    Just enc -> do
      unless (tKind t == KBytea) $ throwIO (sqlError "42804" "JSON ENCODING clause is only allowed for bytea input type")
      unless (map toUpper enc == "UTF8") $ throwIO (sqlError "22023" ("invalid source encoding name \"" ++ map toUpper enc ++ "\""))
    Nothing -> pure ()
  case () of
    _
      | tKind t == KBytea && jpFormat p -> pure (BindBytea e)
      | tKind t `elem` [KUnknown, KJsonb] -> pure (BindItem e)
      | tKind t == KJson || (tKind t == KText && jpFormat p) ->
          pure (BindJsonb (asJsonb (mkExpr tJsonb (\m -> exRun e m >>= \v -> if isNull v then pure (nullOf tJsonb) else castValue Nothing v tJsonb))))
      | jpFormat p -> pure (BindJsonb toJsonb)
      | tKind t `elem` [KBool, KText, KDecimal, KF32, KF64] || isInteger t -> pure (BindItem e)
      | tKind t `elem` [KDate, KTimestamp, KTimestamptz] -> throwIO (featureNotSupported "a date/time PASSING value is not supported yet")
      | otherwise -> pure (BindJsonb toJsonb)

-- | Evaluate the PASSING values into jsonpath items (SQL NULL is JSON null).
passingItems :: Meter -> [JsonBind] -> IO [Json]
passingItems m = mapM one
  where
    one b = do
      v <- exRun (bindExpr b) m
      case (b, vDatum v) of
        (_, DNull) -> pure JNull
        (_, DJsonb x) -> pure x
        (_, DBool x) -> pure (JBool x)
        (_, DInt n) -> pure (JNumber (decFromInteger (toInteger n)))
        (_, DDec d) -> pure (JNumber d)
        (_, DText s) -> pure (JString s)
        (_, DFloat f) -> do
          when (isNaN f || isInfinite f) $ throwIO (featureNotSupported "a NaN or infinite float PASSING value is not supported yet")
          -- float8_numeric / float4_numeric: %.15g (%.6g) of the exact value, read back (§5.4)
          pure (JNumber (floatSigDigits (if tKind (vType v) == KF32 then 6 else 15) f))
        (BindBytea _, DBytes bs) -> do
          chargeN m costOperatorEval
          t <- utf8Text bs
          x <- castValue Nothing (vText t) tJsonb
          case vDatum x of
            DJsonb y -> pure y
            _ -> pure JNull
        _ -> pure JNull

-- | A float as `%.<n>g` reads back as a decimal: n significant digits, trailing zeros dropped.
floatSigDigits :: Int -> Double -> Decimal
floatSigDigits n x
  | x == 0 = decFromInteger 0
  | otherwise =
      let r = toRational x
          a = abs r
          e0 = floor (logBase 10 (abs x) :: Double) :: Integer
          e = head ([k | k <- [e0 - 1, e0, e0 + 1], 10 ^^ k <= a, a < 10 ^^ (k + 1)] ++ [e0])
          s0 = toInteger n - 1 - e
          c0 = round (r * 10 ^^ s0) :: Integer
          strip c s = if s > 0 && c `mod` 10 == 0 then strip (c `div` 10) (s - 1) else (c, s)
          (c1, s1) = strip c0 s0
       in if s1 < 0 then Decimal (c1 * 10 ^ negate s1) 0 else Decimal c1 (fromInteger s1)

-- | Check UTF-8 bytes as text as convert_from(…, 'UTF8') does (22021 naming the bad sequence).
utf8Text :: B.ByteString -> IO String
utf8Text bs = go 0
  where
    n = B.length bs
    go i
      | i >= n = pure (decode bs)
      | otherwise =
          let b0 = B.index bs i
              len
                | b0 < 0x80 = 1
                | b0 >= 0xC2 && b0 <= 0xDF = 2
                | b0 >= 0xE0 && b0 <= 0xEF = 3
                | b0 >= 0xF0 && b0 <= 0xF4 = 4
                | otherwise = 0
              cont k = i + k < n && B.index bs (i + k) >= 0x80 && B.index bs (i + k) <= 0xBF
              secondOk = case (b0, len) of
                (0xE0, _) -> i + 1 < n && B.index bs (i + 1) >= 0xA0
                (0xED, _) -> i + 1 < n && B.index bs (i + 1) <= 0x9F
                (0xF0, _) -> i + 1 < n && B.index bs (i + 1) >= 0x90
                (0xF4, _) -> i + 1 < n && B.index bs (i + 1) <= 0x8F
                _ -> True
              ok = b0 /= 0 && len > 0 && all cont [1 .. len - 1] && secondOk
           in if ok
                then go (i + len)
                else do
                  let shown = B.take (max 1 (min (if len == 0 then 1 else len) (n - i))) (B.drop i bs)
                  throwIO (sqlError "22021" ("invalid byte sequence for encoding \"UTF8\": " ++ unwords [hex2 w | w <- B.unpack shown]))
    hex2 w = let s = "0123456789abcdef" in ['0', 'x', s !! fromIntegral (w `div` 16), s !! fromIntegral (w `mod` 16)]

-- | The context item as a jsonb document (a json or text context parsed; its errors propagate).
contextJson :: Value -> IO Json
contextJson v = case vDatum v of
  DJsonb j -> pure j
  _ -> do
    x <- castValue Nothing v {vType = if tKind (vType v) == KJson then vType v else tText} tJsonb
    case vDatum x of
      DJsonb j -> pure j
      _ -> pure JNull

_unusedSJ :: (Int64, Bool)
_unusedSJ = (0, isJust (Nothing :: Maybe ()))
