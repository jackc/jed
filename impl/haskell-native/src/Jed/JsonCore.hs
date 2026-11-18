-- | Strict RFC 8259 input and the canonical jsonb form (spec/design/json.md).
module Jed.JsonCore
  ( parseJson
  , validateJson
  , decodeCheck
  , jsonRoot
  , canonicalJson
  , compareJson
  , jsonGet
  , jsonIndex
  , checkJsonDepth
  , checkValueDepth
  , jsonRenderedBytes
  ) where

import Data.Char (chr, digitToInt, isDigit, isHexDigit, ord)
import Data.Int (Int64)
import Data.List (sortBy)
import Data.Maybe (isJust)
import qualified Data.Map.Strict as M
import Jed.Decimal
import Jed.Error
import Jed.JsonTypes
import Jed.Value (Value (..), Datum (..))
import Jed.Utf8 (utf8Length)

invalidJson :: SqlError
invalidJson = invalidText "invalid input syntax for type json"

-- | Parse JSON text. With decode, \u escapes must form valid scalar values and numbers are exact.
parseJson :: Bool -> String -> Result Json
parseJson decode text = do
  (v, rest) <- node decode decode 0 text
  if null (dropWhile isWs rest) then Right v else Left invalidJson

-- | Validation-only parse for the textual json type (numbers are not materialized).
validateJson :: String -> Result ()
validateJson text = do
  (_, rest) <- node False False 0 text
  if null (dropWhile isWs rest) then Right () else Left invalidJson

-- | De-escape the whole document (json.md §4.2): `\u0000` is 22P05, an unpaired surrogate 22P02.
decodeCheck :: String -> Result ()
decodeCheck text = () <$ parseJson True text

-- | The document's root character (its opening bracket, or a scalar's first character).
jsonRoot :: String -> Maybe Char
jsonRoot text = case dropWhile isWs text of
  (c : _) -> Just c
  [] -> Nothing

isWs :: Char -> Bool
isWs c = c == ' ' || c == '\r' || c == '\n' || c == '\t'

node :: Bool -> Bool -> Int -> String -> Result (Json, String)
node decode exact depth s0 = case dropWhile isWs s0 of
  [] -> Left invalidJson
  ('[' : r) -> do
    if depth >= 256 then Left (sqlError "54001" "json nesting depth exceeds the maximum of 256") else pure ()
    case dropWhile isWs r of
      (']' : r') -> Right (JArray [], r')
      _ -> elems [] r
    where
      elems acc s = do
        (v, s1) <- node decode exact (depth + 1) s
        case dropWhile isWs s1 of
          (',' : s2) -> elems (v : acc) s2
          (']' : s2) -> Right (JArray (reverse (v : acc)), s2)
          _ -> Left invalidJson
  ('{' : r) -> do
    if depth >= 256 then Left (sqlError "54001" "json nesting depth exceeds the maximum of 256") else pure ()
    case dropWhile isWs r of
      ('}' : r') -> Right (JObject [], r')
      _ -> members [] r
    where
      members acc s = case dropWhile isWs s of
        ('"' : s1) -> do
          (k, s2) <- str decode s1
          case dropWhile isWs s2 of
            (':' : s3) -> do
              (v, s4) <- node decode exact (depth + 1) s3
              case dropWhile isWs s4 of
                (',' : s5) -> members ((k, v) : acc) s5
                ('}' : s5) -> Right (JObject (reverse ((k, v) : acc)), s5)
                _ -> Left invalidJson
            _ -> Left invalidJson
        _ -> Left invalidJson
  ('"' : r) -> do
    (k, r') <- str decode r
    Right (JString k, r')
  s
    | take 4 s == "null" -> Right (JNull, drop 4 s)
    | take 4 s == "true" -> Right (JBool True, drop 4 s)
    | take 5 s == "false" -> Right (JBool False, drop 5 s)
    | otherwise -> number s
  where
    number s = do
      let (neg, s1) = case s of ('-' : x) -> ("-", x); _ -> ("", s)
      (ip, s2) <- case s1 of
        ('0' : x) -> case x of
          (d : _) | isDigit d -> Left invalidJson
          _ -> Right ("0", x)
        (d : _) | isDigit d -> Right (span isDigit s1)
        _ -> Left invalidJson
      (fp, s3) <- case s2 of
        ('.' : x) -> let (ds, y) = span isDigit x in if null ds then Left invalidJson else Right ('.' : ds, y)
        _ -> Right ("", s2)
      (ep, s4) <- case s3 of
        (e : x) | e == 'e' || e == 'E' ->
          let (sg, y) = case x of ('+' : z) -> ("+", z); ('-' : z) -> ("-", z); _ -> ("", x)
              (ds, z) = span isDigit y
           in if null ds then Left invalidJson else Right ("e" ++ sg ++ ds, z)
        _ -> Right ("", s3)
      d <- if exact then decParse (neg ++ ip ++ fp ++ ep) else Right (decZero 0)
      Right (JNumber d, s4)

str :: Bool -> String -> Result (String, String)
str decode = go []
  where
    go acc s = case s of
      [] -> Left invalidJson
      ('"' : r) -> Right (reverse acc, r)
      (c : r)
        | c < ' ' -> Left invalidJson
        | c /= '\\' -> go (c : acc) r
        | otherwise -> case r of
            [] -> Left invalidJson
            (e : r1) -> case e of
              '"' -> go ('"' : acc) r1
              '\\' -> go ('\\' : acc) r1
              '/' -> go ('/' : acc) r1
              'b' -> go ('\b' : acc) r1
              'f' -> go ('\f' : acc) r1
              'n' -> go ('\n' : acc) r1
              'r' -> go ('\r' : acc) r1
              't' -> go ('\t' : acc) r1
              'u' -> do
                (p, r2) <- hex4 r1
                if decode && p == 0 then Left (sqlError "22P05" "unsupported Unicode escape sequence") else pure ()
                -- a surrogate pair combines; unpaired, it is 22P02 when decoding and kept when lexing
                let lowAfter = case r2 of
                      ('\\' : 'u' : r3) | Right (lo, r4) <- hex4 r3, lo >= 0xdc00 && lo <= 0xdfff -> Just (lo, r4)
                      _ -> Nothing
                if p >= 0xd800 && p <= 0xdbff && (decode || isJust lowAfter)
                  then case lowAfter of
                    Just (lo, r4) -> go (chr (0x10000 + (p - 0xd800) * 0x400 + (lo - 0xdc00)) : acc) r4
                    Nothing -> case r2 of
                      ('\\' : 'u' : r3) -> hex4 r3 >> Left invalidJson
                      _ -> Left invalidJson
                  else
                    if decode && p >= 0xdc00 && p <= 0xdfff
                      then Left invalidJson
                      else go (chr p : acc) r2
              _ -> Left invalidJson
    hex4 s =
      let h = take 4 s
       in if length h == 4 && all isHexDigit h then Right (foldl (\a c -> a * 16 + digitToInt c) 0 h, drop 4 s) else Left invalidJson

-- | jsonb canonical form: duplicate keys keep the last value; keys order by UTF-8 length then
-- code point order.
canonicalJson :: Json -> Json
canonicalJson = \case
  JArray xs -> JArray (map canonicalJson xs)
  JObject ms ->
    let uniq = M.toList (M.fromList [(k, canonicalJson v) | (k, v) <- ms])
     in JObject (sortBy (\(a, _) (b, _) -> compare (utf8Length a, a) (utf8Length b, b)) uniq)
  j -> j

compareJson :: Json -> Json -> Ordering
compareJson = cmp True
  where
    cmp root a b
      | root, JArray [] <- a, notContainer b = LT
      | root, JArray [] <- b, notContainer a = GT
      | jsonKindOrd a /= jsonKindOrd b = compare (jsonKindOrd a) (jsonKindOrd b)
      | otherwise = case (a, b) of
          (JNull, JNull) -> EQ
          (JString x, JString y) -> compare x y
          (JNumber x, JNumber y) -> compare x y
          (JBool x, JBool y) -> compare x y
          (JArray xs, JArray ys) -> compare (length xs) (length ys) <> mconcat (zipWith (cmp False) xs ys)
          (JObject xs, JObject ys) -> compare (length xs) (length ys) <> mconcat (zipWith (\(k1, v1) (k2, v2) -> compare k1 k2 <> cmp False v1 v2) xs ys)
          _ -> EQ
    notContainer j = case j of JArray _ -> False; JObject _ -> False; _ -> True

jsonGet :: String -> Json -> Maybe Json
jsonGet k (JObject ms) = case [v | (k', v) <- reverse ms, k' == k] of (v : _) -> Just v; [] -> Nothing
jsonGet _ _ = Nothing

jsonIndex :: Integer -> Json -> Maybe Json
jsonIndex i (JArray xs) =
  let n = toInteger (length xs)
      i' = if i < 0 then i + n else i
   in if i' < 0 || i' >= n then Nothing else Just (xs !! fromInteger i')
jsonIndex _ _ = Nothing

checkJsonDepth :: Json -> Result ()
checkJsonDepth = go 0
  where
    go d j = case j of
      JArray xs -> if d >= 256 then Left depthErr else mapM_ (go (d + 1)) xs
      JObject ms -> if d >= 256 then Left depthErr else mapM_ (go (d + 1) . snd) ms
      _ -> Right ()
    depthErr = sqlError "54001" "json nesting depth exceeds the maximum of 256"

-- | A constructed json / jsonb value's nesting depth (json.md §6.4): a jsonb tree, or json text
-- scanned bracket by bracket outside its strings.
checkValueDepth :: Value -> Result ()
checkValueDepth v = case vDatum v of
  DJsonb j -> checkJsonDepth j
  DJson t -> scan (0 :: Int) False False t
  _ -> Right ()
  where
    scan _ _ _ [] = Right ()
    scan d inStr esc (c : rest)
      | inStr = if esc then scan d True False rest else if c == '\\' then scan d True True rest else scan d (c /= '"') False rest
      | c == '"' = scan d True False rest
      | c == '[' || c == '{' = if d >= 256 then Left (sqlError "54001" "json nesting depth exceeds the maximum of 256") else scan (d + 1) False False rest
      | c == ']' || c == '}' = scan (d - 1) False False rest
      | otherwise = scan d False False rest

jsonRenderedBytes :: Json -> Int64
jsonRenderedBytes = \case
  JNull -> 4
  JBool b -> if b then 4 else 5
  JNumber d -> fromIntegral (length (decRender d))
  JString s -> quoted s
  JArray xs -> 2 + sum [(if i == 0 then 0 else 2) + jsonRenderedBytes x | (i, x) <- zip [0 :: Int ..] xs]
  JObject ms -> 2 + sum [(if i == 0 then 0 else 2) + quoted k + 2 + jsonRenderedBytes v | (i, (k, v)) <- zip [0 :: Int ..] ms]
  where
    quoted s = 2 + sum (map w s)
    w c
      | c `elem` ("\"\\\b\f\n\r\t" :: String) = 2
      | ord c < 32 = 6
      | ord c < 128 = 1
      | ord c < 2048 = 2
      | ord c < 65536 = 3
      | otherwise = 4
