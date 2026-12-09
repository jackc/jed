-- | Catalog-resolved scalar functions (spec/functions/catalog.toml, functions.md): overload
-- selection by argument-coercion cost over the shared catalog, then a per-name kernel. Every call
-- node charges one operator_eval; amplifiers and exact-numeric work charge their documented
-- extras (cost.md §3).
module Jed.Functions
  ( scalarCall
  , normalizeNamed
  , callOrigins
  , decPower
  ) where

import Control.Exception (throwIO)
import Control.Monad (forM, forM_, unless, when)
import Data.Bits (shiftL, shiftR, xor, (.&.), (.|.), complement)
import qualified Data.ByteString as B
import Data.Char (isAsciiLower, isAsciiUpper, isDigit, ord, chr, toLower, toUpper)
import Data.Int (Int64)
import Data.List (isPrefixOf, findIndex, elemIndex)
import Data.Maybe (fromMaybe, isNothing)
import Data.Word (Word64)
import Numeric (showHex)
import Jed.Ast
import Jed.Casts
import Jed.Decimal
import Jed.Error
import Jed.Expr
import Jed.Gen.ArgCoercion
import Jed.Gen.Costs
import Jed.Gen.Functions
import Jed.Gen.Keywords
import Jed.Meter
import Jed.Temporal (makeDate)
import Jed.Types
import Jed.Digest (md5Hex, shaDigest)
import Jed.Utf8 (utf8Length)
import qualified Jed.Utf8 as Utf8
import Jed.Value

-- | Literal origins distinguish untyped literal adaptation from conversion of typed values.
callOrigins :: [Expr] -> [String]
callOrigins = map origin
  where
    origin (Lit LInteger _) = "integer_literal"
    origin (Lit LDecimal _) = "decimal_literal"
    origin (Lit LString _) = "string_literal"
    origin (Lit LWord "null") = "unknown"
    -- a bare parameter has no context of its own: it adopts its slot (functions.md §9.1)
    origin (Param _) = "unknown"
    origin _ = "value"

-- | Bind named and defaulted arguments positionally from the catalog's argument names.
normalizeNamed :: FuncCall -> IO FuncCall
normalizeNamed f = do
  let named = any isNamed (fArgs f)
      sigs = [s | s <- functionFacts, ffName s == fName f, not (null (ffArgNames s))]
  if null sigs
    then do
      when named $ throwIO (undefinedFunction ("function " ++ fName f ++ " has no named parameters"))
      pure f
    else try sigs
  where
    isNamed (NamedArg _ _) = True
    isNamed _ = False
    try [] = throwIO (undefinedFunction ("function " ++ fName f ++ "() arguments do not match"))
    try (s : rest) = do
      r <- place s
      maybe (try rest) (\as -> pure f {fArgs = as}) r
    place s = do
      let n = ffArity s
          go _ [] acc = pure (Just acc)
          go pos (a : as) acc = do
            let (idx, v, pos') = case a of
                  NamedArg nm e -> (fromMaybe (-1) (elemIndex nm (ffArgNames s)), e, pos)
                  e -> (pos, e, pos + 1)
            if idx < 0 || idx >= n
              then pure Nothing
              else do
                when (isJustAt idx acc) $ throwIO (syntaxError "argument supplied more than once")
                go pos' as (setAt idx v acc)
      r <- go 0 (fArgs f) (replicate n Nothing)
      pure $ case r of
        Nothing -> Nothing
        Just slots ->
          let defaults = ffDefaults s
              fill i Nothing =
                let di = i - (n - length defaults)
                 in if di < 0 then Nothing else Just (Lit LInteger (defaults !! di))
              fill _ v = v
              filled = zipWith fill [0 ..] slots
           in sequence filled
    isJustAt i xs = maybe False (const True) (xs !! i)
    setAt i v xs = take i xs ++ [Just v] ++ drop (i + 1) xs

floatMath :: [String]
floatMath = ["sqrt", "exp", "ln", "log", "log10", "pow", "power", "sin", "cos", "tan", "cbrt", "pi", "radians", "degrees", "asin", "acos", "atan", "atan2", "cot", "sinh", "cosh", "tanh", "asinh", "acosh", "atanh"]

supported :: [String]
supported =
  [ "overlay", "quote_literal", "quote_ident", "quote_nullable", "make_date", "uuid_extract_version", "uuid_extract_timestamp", "abs", "round", "trunc", "ceil", "ceiling", "floor", "sign", "scale", "min_scale", "trim_scale", "factorial"
  , "length", "char_length", "character_length", "octet_length", "bit_length", "substr", "substring"
  , "left", "right", "reverse", "strpos", "starts_with", "ascii", "chr", "btrim", "ltrim", "rtrim", "split_part"
  , "md5", "sha224", "sha256", "sha384", "sha512", "get_byte", "set_byte", "get_bit", "set_bit", "to_hex", "decode", "encode"
  , "repeat", "lpad", "rpad", "replace", "lower", "upper", "initcap", "translate", "position"
  ]

-- | Resolve a catalog scalar call over already-resolved arguments; Nothing when the name is not a
-- catalog scalar this module owns.
scalarCall :: String -> [Expression] -> [String] -> IO (Maybe Expression)
scalarCall name args origins
  | name `elem` ["mod", "div", "gcd", "lcm"] = Just <$> numericPair name args origins
  | name == "width_bucket" = Just <$> widthBucket args origins
  | name `notElem` supported && name `notElem` floatMath = pure Nothing
  | otherwise = do
      let cands0 = candidates name args origins False
          fallback = null cands0
          cands1 = if fallback then candidates name args origins True else cands0
      when (null cands1) $ throwIO (undefinedFunction ("function " ++ name ++ " does not exist for argument types"))
      cands <- narrow fallback cands1 0
      when (length cands /= 1) $ throwIO (sqlError "42725" ("function " ++ name ++ " is ambiguous"))
      let (fact, targets) = head cands
      -- a bound parameter's value must suit the family its slot adopted (api.md §5: 42804)
      forM_ (zip3 args origins (ffFamilies fact)) $ \(a, o, fam) ->
        when (o == "unknown" && tKind (exType a) /= KUnknown && not (bindsTo fam (exType a))) $
          throwIO (typeMismatch ("parameter of type " ++ typeName (exType a) ++ " does not match the " ++ fam ++ " argument of " ++ name))
      if name == "substring" && length (ffFamilies fact) > 1 && ffFamilies fact !! 1 == "text"
        then pure Nothing
        else do
          let converted = zipWith convert args targets
          result <-
            if ffResult fact == "promoted"
              then pure (exType (head converted))
              else throwR (namedType (ffResult fact))
          let allConst = all exConstant args
          pure . Just $
            mkExpr result $ \m -> do
              operation m
              -- STRICT, but every argument is evaluated first, left to right: a NULL argument
              -- never skips a later one's charges or errors (functions.md §3, cost.md §3).
              -- quote_nullable is the non-strict exception.
              vals <- mapM (\e -> exRun e m) converted
              if any isNull vals && name /= "quote_nullable"
                then pure (nullOf result)
                else do
                  out <- evaluate name vals result m
                  when (name `elem` ["encode", "overlay", "quote_literal", "quote_ident", "quote_nullable"] && not allConst) $
                    scalarInput m (fromIntegral (valueBytes out))
                  pure out
  where
    narrow fallback cs i
      | length cs <= 1 || i >= length args = pure cs
      | origins !! i /= "unknown" && not (fallback && origins !! i == "string_literal") = narrow fallback cs (i + 1)
      | otherwise = do
          let fams = [ffFamilies f !! i | (f, _) <- cs]
              selected = if "text" `elem` fams then "text" else head fams
              disagree = "text" `notElem` fams && any (/= head fams) fams
          when disagree $ throwIO (sqlError "42725" ("function " ++ name ++ " is ambiguous"))
          narrow fallback [c | c@(f, _) <- cs, ffFamilies f !! i == selected] (i + 1)
    convert e Nothing = e
    convert e (Just target0) =
      let target = if tKind target0 == KDecimal && isInteger (exType e) then exType e else target0
       in if target == exType e
            then e
            else
              let widen = tKind (exType e) == KF32 && tKind target == KF64
               in case exFolded e of
                    -- a folded constant f32 argument widens at plan time (planner.md §3.7)
                    Just v | widen -> constExpr (if isNull v then nullOf target else vFloat target (floatOf v))
                    _ -> (mkExpr target $ \m -> do
                       when widen (operation m)
                       v <- exRun e m
                       castPure v target)
                      {exConstant = exConstant e}

-- | Whether a bound value of this type binds into a slot of this family.
bindsTo :: String -> SqlType -> Bool
bindsTo fam t
  | fam == "any" || family t == fam = True
  | fam == "decimal" = isInteger t
  | fam == "float" = isInteger t || tKind t == KDecimal
  | tKind t == KText = fam `elem` ["bytea", "uuid", "date", "timestamp", "timestamptz", "interval", "json", "jsonb", "jsonpath"]
  | otherwise = False

valueBytes :: Value -> Int
valueBytes v = case vDatum v of
  DBytes b -> B.length b
  DText s -> utf8Length s
  _ -> 0

family :: SqlType -> String
family t
  | isInteger t = "integer"
  | isFloat t = "float"
  | otherwise = kindId (tKind t)

familyType :: String -> Maybe SqlType
familyType = \case
  "integer" -> Just tI64
  "float" -> Just tF64
  "any" -> Nothing
  f -> either (const Nothing) Just (namedType f)

-- | Lowest-total-coercion-cost catalog facts for these arguments, with per-argument targets.
candidates :: String -> [Expression] -> [String] -> Bool -> [(FunctionFact, [Maybe SqlType])]
candidates name args origins stringFallback =
  let scored = [(s, f, ts) | f <- functionFacts, ffName f == name, ffArity f == length args, not (any (\x -> "any" `isPrefixOf` x && x /= "any") (ffFamilies f)), Just (s, ts) <- [score f]]
      best = minimum (map (\(s, _, _) -> s) scored)
   in if null scored then [] else [(f, ts) | (s, f, ts) <- scored, s == best]
  where
    score f = go 0 [] (zip3 args origins (ffFamilies f))
      where
        go acc ts [] = Just (acc :: Int, reverse ts)
        go acc ts ((a, o, slot) : rest)
          | stringFallback && o == "string_literal" && slot `notElem` ["text", "any", "bytea", "uuid", "date", "timestamp", "timestamptz", "interval", "json", "jsonb", "jsonpath"] = Nothing
          | unknown || slot == "any" || family (exType a) == slot =
              let t0 = if unknown then familyType slot else Just (exType a)
                  t = if slot == "float" && ffResult f == "f64" then Just tF64 else t0
               in go acc (t : ts) rest
          | otherwise =
              let opts = [(c, dest) | (from, to, c) <- argCoercions, from == kindId (tKind (exType a)) || from == o, Right dest <- [namedType to], family dest == slot]
               in if null opts
                    then Nothing
                    else
                      let (c, dest) = foldr1 (\x y -> if fst y < fst x then y else x) opts
                       in go (acc + c) (Just dest : ts) rest
          where
            unknown = o == "unknown" || (stringFallback && o == "string_literal")

i32 :: Integral a => a -> Value
i32 n = vInt tI32 (fromIntegral n)

decOfV :: Value -> Decimal
decOfV v = if isInteger (vType v) then decFromInteger (toInteger (intOf v)) else decOf v

evaluate :: String -> [Value] -> SqlType -> Meter -> IO Value
evaluate name a result m
  | name `elem` floatMath && tKind result == KDecimal = do
      let first = decOfV (head a)
      vDec <$> case name of
        "sqrt" -> decSqrt first m
        "exp" -> decExp first m
        "ln" -> decLn first m
        "log10" -> decLog10 first m
        "log" -> if length a == 1 then decLog10 first m else decLog first (decOfV (a !! 1)) m
        _ | name `elem` ["pow", "power"] -> decPower first (decOfV (a !! 1)) m
        _ -> throwIO (featureNotSupported ("numeric function " ++ name ++ " is not implemented"))
  | name `elem` floatMath = vFloat tF64 <$> floatEval name (map floatOf a)
  | name `elem` ["abs", "round", "trunc", "ceil", "ceiling", "floor", "sign", "scale", "min_scale", "trim_scale", "factorial"] = numeric name a result m
  | otherwise = case name of
      "quote_nullable" | isNull first -> pure (vText "NULL")
      _ | name `elem` ["quote_literal", "quote_nullable"] -> pure (vText (quoteLiteral (textOf first)))
      "quote_ident" -> pure (vText (quoteIdent (textOf first)))
      "make_date" -> vDate <$> throwR (makeDate (toInteger (intOf (a !! 0))) (toInteger (intOf (a !! 1))) (toInteger (intOf (a !! 2))))
      "uuid_extract_timestamp" -> case vDatum first of
        DUuid hi lo -> pure (maybe (nullOf tTimestamptz) (vTs tTimestamptz) (uuidMicros hi lo))
        _ -> pure (nullOf tTimestamptz)
      "uuid_extract_version" -> case vDatum first of
        DUuid hi lo | lo `shiftR` 62 == 2 -> pure (vInt tI16 (fromIntegral ((hi `shiftR` 12) .&. 15)))
        _ -> pure (nullOf tI16)
      "repeat" -> vText <$> textRepeat (textOf first) (intOf (a !! 1)) m
      _ | name `elem` ["lpad", "rpad"] -> vText <$> textPad (textOf first) (intOf (a !! 1)) (if length a == 3 then textOf (a !! 2) else " ") (name == "lpad") m
      "replace" -> vText <$> textReplace (textOf first) (textOf (a !! 1)) (textOf (a !! 2)) m
      "encode" -> vText <$> throwR (encodeBinary (bytesOf first) (textOf (a !! 1)))
      "decode" -> vBytes <$> throwR (decodeBinary (textOf first) (textOf (a !! 1)))
      "md5" -> pure (vText (md5Hex (if bytes then bytesOf first else Utf8.encode text)))
      _ | Just d <- shaDigest name (bytesOf first) -> pure (vBytes d)
      "to_hex" -> pure (vText (showHex (fromIntegral (intOf first) :: Word64) ""))
      _ | name `elem` ["get_byte", "set_byte", "get_bit", "set_bit"] -> bitByte
      _ -> textKernel
  where
    first = head a
    bytes = tKind (vType first) == KBytea
    text = textOf first
    bitByte = do
      let d = bytesOf first
          pos = intOf (a !! 1)
          bit = "bit" `isSuffixOfS` name
          limit = fromIntegral (B.length d) * (if bit then 8 else 1)
      when (pos < 0 || pos >= limit) $ throwIO (sqlError "2202E" ("index " ++ show pos ++ " out of valid range, 0.." ++ show (limit - 1)))
      let idx = fromIntegral (if bit then pos `div` 8 else pos)
          sh = fromIntegral (pos `mod` 8)
          byte = B.index d idx
      if "get" `isPrefixOf` name
        then pure (i32 (if bit then (byte `shiftR` sh) .&. 1 else byte))
        else do
          let rep = intOf (a !! 2)
          nb <-
            if bit
              then do
                when (rep /= 0 && rep /= 1) $ throwIO (sqlError "22023" "new bit must be 0 or 1")
                pure ((byte .&. complement (1 `shiftL` sh)) .|. (fromIntegral rep `shiftL` sh))
              else pure (fromIntegral rep)
          pure (vBytes (B.concat [B.take idx d, B.singleton nb, B.drop (idx + 1) d]))
    textKernel = case name of
      "lower" -> pure (vText (map toLower text))
      "upper" -> pure (vText (map toUpper text))
      "initcap" -> pure (vText (initcap text))
      "translate" -> do
        let from = textOf (a !! 1)
            to = textOf (a !! 2)
            tr c = case elemIndex c from of
              Nothing -> [c]
              Just i -> [to !! i | i < length to]
        pure (vText (concatMap tr text))
      _ | name `elem` ["length", "char_length", "character_length"] -> pure (i32 (if bytes then B.length (bytesOf first) else length (cmpText first)))
      _ | name `elem` ["octet_length", "bit_length"] -> do
        let n = if bytes then B.length (bytesOf first) else utf8Length text
        pure (i32 (n * (if name == "bit_length" then 8 else 1)))
      "overlay" -> do
        let start = toInteger (intOf (a !! 2))
        when (start <= 0) $ throwIO (sqlError "22011" "negative substring length not allowed")
        let len = if bytes then B.length (bytesOf first) else length text
            count = if length a == 4 then toInteger (intOf (a !! 3)) else toInteger (if bytes then B.length (bytesOf (a !! 1)) else length (textOf (a !! 1)))
            end = start + count
        when (end > toInteger (maxBound :: Int64) || end < toInteger (minBound :: Int64) || end < -2147483648 || end > 2147483647) $ throwIO (overflow "numeric value out of range")
        let hd = fromInteger (min (toInteger len) (start - 1))
            tl = fromInteger (min (toInteger len) (max end 1 - 1))
        if bytes
          then let s = bytesOf first in pure (vBytes (B.concat [B.take hd s, bytesOf (a !! 1), B.drop tl s]))
          else pure (vText (take hd text ++ textOf (a !! 1) ++ drop tl text))
      _ | name `elem` ["substr", "substring"] -> do
        let len = toInteger (if bytes then B.length (bytesOf first) else length text)
            start = toInteger (intOf (a !! 1))
            count = if length a == 3 then toInteger (intOf (a !! 2)) else toInteger (maxBound :: Int64)
        when (count < 0) $ throwIO (sqlError "22011" "negative substring length not allowed")
        let end = if length a == 2 then toInteger (maxBound :: Int64) else start + count
            b = fromInteger (min len (max 1 start - 1))
            e = fromInteger (min len (max 1 end - 1))
            e' = max b e
        if bytes
          then pure (vBytes (B.take (e' - b) (B.drop b (bytesOf first))))
          else pure (vText (take (e' - b) (drop b text)))
      _ | name `elem` ["left", "right"] -> do
        let len = toInteger (length text)
            req = toInteger (intOf (a !! 1))
            count = if req >= 0 then min req len else max 0 (len + req)
            start = if name == "left" then 0 else len - count
        pure (vText (take (fromInteger count) (drop (fromInteger start) text)))
      "reverse" -> pure (vText (reverse text))
      _ | name `elem` ["strpos", "position"] ->
        if bytes
          then do
            let (pre, post) = B.breakSubstring (bytesOf (a !! 1)) (bytesOf first)
            pure (i32 (if B.null post && not (B.null (bytesOf (a !! 1))) then 0 else B.length pre + 1))
          else pure (i32 (maybe 0 (+ 1) (findSub (textOf (a !! 1)) text)))
      "starts_with" -> pure (vBool (textOf (a !! 1) `isPrefixOf` text))
      "ascii" -> pure (i32 (if null text then 0 else ord (head text)))
      "chr" -> do
        let code = intOf first
        when (code < 0) $ throwIO (sqlError "22023" "character number must be positive")
        when (code == 0) $ throwIO (sqlError "54000" "null character not permitted")
        when (code > 0x10ffff || (code >= 0xd800 && code <= 0xdfff)) $ throwIO (sqlError "54000" "requested character too large for encoding")
        pure (vText [chr (fromIntegral code)])
      _ | name `elem` ["btrim", "ltrim", "rtrim"] ->
        if bytes
          then do
            let rm = bytesOf (a !! 1)
                s0 = bytesOf first
                s1 = if name /= "rtrim" then B.dropWhile (`B.elem` rm) s0 else s0
                s2 = if name /= "ltrim" then B.dropWhileEnd (`B.elem` rm) s1 else s1
            pure (vBytes s2)
          else do
            let rm = if length a == 1 then " " else textOf (a !! 1)
                s1 = if name /= "rtrim" then dropWhile (`elem` rm) text else text
                s2 = if name /= "ltrim" then reverse (dropWhile (`elem` rm) (reverse s1)) else s1
            pure (vText s2)
      "split_part" -> vText <$> splitPart text (textOf (a !! 1)) (intOf (a !! 2))
      _ -> throwIO (sqlError "XX000" ("missing scalar kernel " ++ name))

isSuffixOfS :: String -> String -> Bool
isSuffixOfS s t = reverse s `isPrefixOf` reverse t

bytesOf :: Value -> B.ByteString
bytesOf v = case vDatum v of
  DBytes b -> b
  _ -> B.empty

findSub :: String -> String -> Maybe Int
findSub needle hay = findIndex (needle `isPrefixOf`) (tailsS hay)
  where
    tailsS [] = [[]]
    tailsS s@(_ : r) = s : tailsS r

initcap :: String -> String
initcap = go False
  where
    go _ [] = []
    go word (c : cs) =
      let alnum = isAsciiLower c || isAsciiUpper c || isDigit c
          c' = if not word then (if isAsciiLower c then toUpper c else c) else (if isAsciiUpper c then toLower c else c)
       in c' : go alnum cs

splitPart :: String -> String -> Int64 -> IO String
splitPart text sep field0 = do
  when (field0 == 0) $ throwIO (sqlError "22023" "field position must not be zero")
  if null sep
    then pure (if field0 == 1 || field0 == -1 then text else "")
    else do
      let parts = splitOn text
          n = fromIntegral (length parts)
          field = if field0 < 0 then field0 + n + 1 else field0
      pure (if field <= 0 || field > n then "" else parts !! fromIntegral (field - 1))
  where
    splitOn s = case findSub sep s of
      Nothing -> [s]
      Just i -> take i s : splitOn (drop (i + length sep) s)

quoteLiteral :: String -> String
quoteLiteral s =
  (if '\\' `elem` s then "E" else "") ++ "'" ++ concatMap (\c -> if c == '\'' || c == '\\' then [c, c] else [c]) s ++ "'"

quoteIdent :: String -> String
quoteIdent s =
  let safe = not (null s) && and [isAsciiLower c || c == '_' || (i > 0 && isDigit c) | (i, c) <- zip [0 :: Int ..] s]
   in if safe && s `notElem` quotedKeywords then s else "\"" ++ concatMap (\c -> if c == '"' then "\"\"" else [c]) s ++ "\""

uuidMicros :: Word64 -> Word64 -> Maybe Int64
uuidMicros hi lo
  | lo `shiftR` 62 /= 2 = Nothing
  | ver == 7 = Just (fromIntegral (hi `shiftR` 16) * 1000)
  | ver /= 1 = Nothing
  | otherwise =
      let ticks = ((hi .&. 0xfff) `shiftL` 48) .|. (((hi `shiftR` 16) .&. 0xffff) `shiftL` 32) .|. (hi `shiftR` 32)
       in Just ((fromIntegral ticks - 122192928000000000) `quot` 10)
  where
    ver = (hi `shiftR` 12) .&. 15

-- Text amplifiers (exact pre-allocation sizing and scalar-byte accounting) ----------------------

maxResult :: Int64
maxResult = 0x3fffffff

tooLarge :: SqlError
tooLarge = sqlError "54000" "requested length too large"

textRepeat :: String -> Int64 -> Meter -> IO String
textRepeat text count m
  | count <= 0 || null text = pure ""
  | otherwise = do
      let input = fromIntegral (utf8Length text)
      when (count > maxResult || fromIntegral (length text) > maxResult `div` count) $ throwIO tooLarge
      scalarInput m input
      when (input > maxResult `div` count) $ throwIO tooLarge
      scalarOutput m (input * count)
      pure (concat (replicate (fromIntegral count) text))

textPad :: String -> Int64 -> String -> Bool -> Meter -> IO String
textPad text requested fill left m
  | requested <= 0 = pure ""
  | otherwise = do
      when (requested > maxResult) $ throwIO tooLarge
      scalarInput m (fromIntegral (utf8Length text + utf8Length fill))
      let have = fromIntegral (length text)
          kept = take (fromIntegral (min requested have)) text
          keptBytes = fromIntegral (utf8Length kept)
          missing = max 0 (requested - have)
          fillChars = fromIntegral (length fill)
      if fillChars == 0 || missing == 0
        then scalarOutput m keptBytes >> pure kept
        else do
          let cycles = missing `div` fillChars
              tailS = take (fromIntegral (missing `mod` fillChars)) fill
              size = keptBytes + cycles * fromIntegral (utf8Length fill) + fromIntegral (utf8Length tailS)
          when (size > maxResult) $ throwIO tooLarge
          scalarOutput m size
          let padding = concat (replicate (fromIntegral cycles) fill) ++ tailS
          pure (if left then padding ++ kept else kept ++ padding)

textReplace :: String -> String -> String -> Meter -> IO String
textReplace text from to m = do
  let input = fromIntegral (utf8Length text)
  scalarInput m input
  let count = if null from then 0 else countSub text
      countSub s = case findSub from s of
        Nothing -> 0
        Just i -> 1 + countSub (drop (i + length from) s)
      diff = fromIntegral (utf8Length to) - fromIntegral (utf8Length from) :: Int64
  when (count > 0 && diff > 0 && diff > (maxResult - input) `div` count) $ throwIO tooLarge
  let size = input + count * diff
  when (size > maxResult) $ throwIO tooLarge
  scalarOutput m size
  pure (if count == 0 then text else go text)
  where
    go s = case findSub from s of
      Nothing -> s
      Just i -> take i s ++ to ++ go (drop (i + length from) s)

-- Numeric kernels ------------------------------------------------------------------------------

numeric :: String -> [Value] -> SqlType -> Meter -> IO Value
numeric name a result m
  | name == "abs" && isInteger (vType first) = do
      let n = intOf first
      when (n == minBound) $ throwIO (overflow "numeric value out of range")
      throwR (valueOfInteger result (abs (toInteger n)))
  | isFloat (vType first) = do
      let x = floatOf first
      v <- case name of
        "abs" -> pure (abs x)
        _ | name `elem` ["ceil", "ceiling"] -> pure (fromInteger' ceiling x)
        "floor" -> pure (fromInteger' floor x)
        "trunc" -> pure (if x < 0 then fromInteger' ceiling x else fromInteger' floor x)
        "sign" -> pure (if x > 0 then 1 else if x < 0 then -1 else 0)
        "round" -> roundFloat x (if length a == 1 then 0 else toInteger (intOf (a !! 1)))
        _ -> throwIO (sqlError "XX000" "unsupported float scalar")
      throwR (valueOfFloat result v)
  | otherwise = do
      let d = decOfV first
          places = if length a == 1 then 0 else toInteger (intOf (a !! 1))
      case name of
        "abs" -> pure (vDec (decAbs d))
        "round" -> vDec <$> throwR (decRoundPlaces places d)
        "trunc" -> vDec <$> throwR (decTruncatePlaces places d)
        _ | name `elem` ["ceil", "ceiling"] -> vDec <$> throwR (decCeil d)
        "floor" -> vDec <$> throwR (decFloor d)
        "sign" -> pure (vDec (decFromInteger (if decIsZero d then 0 else if decIsNegative d then -1 else 1)))
        "scale" -> pure (i32 (dScale d))
        "min_scale" -> pure (i32 (decMinimumScale d))
        "trim_scale" -> vDec <$> throwR (decRescale (decMinimumScale d) d)
        "factorial" -> do
          let n = intOf first
          when (n < 0) $ throwIO (sqlError "22003" "factorial of a negative number is undefined")
          let loop acc k
                | k > toInteger n = pure acc
                | otherwise = do
                    let next = decFromInteger k
                        work = decGroupsAtScale (dScale acc) acc * decGroupsAtScale (dScale next) next
                    charge m (fromInteger (work - 1) * costDecimalWork)
                    guard m
                    loop (decMulUncapped acc next) (k + 1)
          r <- loop (decFromInteger 1) 2
          vDec <$> throwR (decChecked r)
        _ -> throwIO (sqlError "XX000" "unsupported numeric scalar")
  where
    first = head a
    fromInteger' f x = if isNaN x || isInfinite x then x else let r = fromInteger (f x) in if r == 0 && x < 0 then -0.0 else r

roundFloat :: Double -> Integer -> IO Double
roundFloat v places
  | isNaN v || isInfinite v || v == 0 = pure v
  | places >= 324 = pure v
  | places < -323 = pure (copySign 0 v)
  | otherwise = do
      let factor = 10 ** fromInteger places :: Double
      if factor == 0
        then pure (copySign 0 v)
        else
          if isInfinite factor
            then do
              d <- throwR (decFromDoubleExact v)
              r <- throwR (decRescale (fromInteger places) d)
              pure (copySign (read (decRender r)) v)
            else do
              let shifted = v * factor
              if isNaN shifted || isInfinite shifted
                then pure v
                else do
                  let mag = abs shifted
                      integral = fromInteger (floor mag) :: Double
                      rounded = copySign (integral + (if mag - integral >= 0.5 then 1 else 0)) shifted
                  pure (rounded / factor)

copySign :: Double -> Double -> Double
copySign mag s = if s < 0 || isNegativeZero s then negate (abs mag) else abs mag

floatEval :: String -> [Double] -> IO Double
floatEval "pi" _ = pure pi
floatEval name vs = case name of
  "sqrt" -> do
    when (x < 0) $ throwIO (sqlError "2201F" "cannot take square root of a negative number")
    pure (sqrt x)
  _ | name `elem` ["ln", "log10", "log"] -> do
    when (x <= 0) $ throwIO (sqlError "2201E" "cannot take logarithm of a non-positive number")
    pure (if name == "ln" then log x else logBase10 x)
  "exp" -> checked (exp x) True
  _ | name `elem` ["pow", "power"] -> powerF x y
  "radians" -> checked (x * radiansPerDegree) (x /= 0)
  "degrees" -> checked (x / radiansPerDegree) (x /= 0)
  _ | name `elem` ["sin", "cos", "tan", "cot"] -> do
    when (isInfinite x) $ throwIO (overflow "numeric value out of range")
    pure $ case name of
      "sin" -> sin x
      "cos" -> cos x
      "tan" -> tan x
      _ -> 1 / tan x
  _ | name `elem` ["asin", "acos"] -> do
    when (x < -1 || x > 1) $ throwIO (overflow "numeric value out of range")
    pure (if name == "asin" then asin x else acos x)
  "atan" -> pure (atan x)
  "atan2" -> pure (atan2 x y)
  "cbrt" -> pure (if x < 0 then negate ((negate x) ** (1 / 3)) else cbrtPos x)
  "sinh" -> pure (sinh x)
  "cosh" -> pure (cosh x)
  "tanh" -> pure (tanh x)
  "asinh" -> do
    let mg = abs x
        r = if mg > 1e154 then log mg + log 2 else log1pD (mg + mg * mg / (1 + sqrt (1 + mg * mg)))
    pure (copySign r x)
  "acosh" -> do
    when (x < 1 || isInfinite x) $ throwIO (overflow "numeric value out of range")
    pure (if x > 1e154 then log x + log 2 else log1pD (x - 1 + sqrt (x - 1) * sqrt (x + 1)))
  "atanh" -> do
    when (x < -1 || x > 1) $ throwIO (overflow "numeric value out of range")
    pure (0.5 * log1pD (2 * x / (1 - x)))
  _ -> throwIO (sqlError "XX000" ("missing floating kernel " ++ name))
  where
    x = head vs
    y = if length vs > 1 then vs !! 1 else 0
    checked r nonzero = do
      when (not (isNaN x || isInfinite x) && (isInfinite r || (nonzero && r == 0))) $ throwIO (overflow "numeric value out of range")
      pure r
    cbrtPos v = if v == 0 || isInfinite v || isNaN v then v else let r = v ** (1 / 3); r' = r - (r * r * r - v) / (3 * r * r) in r'

radiansPerDegree :: Double
radiansPerDegree = 0.017453292519943295

logBase10 :: Double -> Double
logBase10 v =
  let r = log v / log 10
      rr = fromInteger (round r) :: Double
   in if abs (r - rr) < 1e-12 && 10 ** rr == v then rr else r

log1pD :: Double -> Double
log1pD v = let u = 1 + v in if u == 1 then v else log u * v / (u - 1)

powerF :: Double -> Double -> IO Double
powerF x y
  | y == 0 || x == 1 = pure 1
  | isNaN x || isNaN y = pure (0 / 0)
  | x == 0 && y < 0 = throwIO (sqlError "2201F" "zero raised to a negative power is undefined")
  | isInfinite y =
      let mg = abs x
       in pure (if mg == 1 then 1 else if (mg > 1) == (y > 0) then 1 / 0 else 0)
  | isInfinite x =
      let r = if y > 0 then 1 / 0 else 0
       in pure (if x < 0 && odd' then negate r else r)
  | x < 0 && not integral = throwIO (sqlError "2201F" "a negative number raised to a non-integer power yields a complex result")
  | otherwise = do
      let r = if x < 0 then (if odd' then negate else id) (abs x ** y) else x ** y
      when (isInfinite r || (x /= 0 && r == 0)) $ throwIO (overflow "numeric value out of range")
      pure r
  where
    integral = fromInteger (floor y) == y
    odd' = integral && abs y < 9007199254740992 && odd (floor (abs y) :: Integer)

-- Numeric pair functions ----------------------------------------------------------------------

missing :: String -> SqlError
missing name = undefinedFunction ("function " ++ name ++ " does not exist for argument types")

numericPair :: String -> [Expression] -> [String] -> IO Expression
numericPair name args origins = do
  when (length args /= 2) $ throwIO (missing name)
  let [o0, o1] = origins
      (l0, r0) = (exType (head args), exType (args !! 1))
      (l, r)
        | o0 == "unknown" && o1 == "unknown" = (tI64, tI64)
        | o0 == "unknown" = (r0, r0)
        | o1 == "unknown" = (l0, l0)
        | otherwise = (l0, r0)
      okT t = isInteger t || tKind t == KDecimal
  unless (okT l && okT r) $ throwIO (missing name)
  let result
        | name == "div" || tKind l == KDecimal || tKind r == KDecimal = tDecimal
        | otherwise = if tKind l == KI64 || tKind r == KI64 then tI64 else if tKind l == KI32 || tKind r == KI32 then tI32 else tI16
  pure $ mkExpr result $ \m -> do
    operation m
    -- both arguments are evaluated before a NULL one yields NULL (functions.md §3)
    a <- exRun (head args) m
    b <- exRun (args !! 1) m
    if isNull a
      then pure (nullOf result)
      else do
        if isNull b
          then pure (nullOf result)
          else
            if isInteger result
              then do
                let x = toInteger (intOf a)
                    y = toInteger (intOf b)
                v <- case name of
                  "mod" -> do
                    when (y == 0) $ throwIO divisionByZero
                    pure (x `rem` y)
                  "gcd" -> gcdI x y
                  _ ->
                    if x == 0 || y == 0
                      then pure 0
                      else do
                        g <- gcdI x y
                        let p = (x `quot` g) * y
                        when (p < toInteger (minBound :: Int64) || p >= toInteger (maxBound :: Int64) + 1 || p == toInteger (minBound :: Int64)) $ throwIO (overflow "numeric value out of range")
                        pure (abs p)
                throwR (valueOfInteger result v)
              else do
                let x = decOfV a
                    y = decOfV b
                v <- case name of
                  "mod" -> do
                    when (decIsZero y) $ throwIO divisionByZero
                    let sc = max (dScale x) (dScale y)
                        work = decGroupsAtScale sc x * decGroupsAtScale sc y
                    charge m (fromInteger (work - 1) * costDecimalWork)
                    guard m
                    throwR (decMod x y)
                  "div" -> do
                    when (decIsZero y) $ throwIO divisionByZero
                    md <- throwR (decMod x y)
                    q <- throwR (decDivInternal (decAddUncapped x (decNegate md)) y 0)
                    throwR (decChecked q)
                  "gcd" -> throwR (gcdD x y)
                  _ -> do
                    let sc = max (dScale x) (dScale y)
                    if decIsZero x || decIsZero y
                      then pure (decZero sc)
                      else do
                        g <- throwR (gcdD x y)
                        q <- throwR (decDiv x g)
                        p <- throwR (decMul q y)
                        throwR (decRescale sc (decAbs p))
                pure (vDec v)
  where
    gcdI x 0 = do
      when (x == toInteger (minBound :: Int64)) $ throwIO (overflow "numeric value out of range")
      pure (abs x)
    gcdI x y = gcdI y (x `rem` y)
    gcdD x y = do
      let sc = max (dScale x) (dScale y)
          loop a b
            | decIsZero b = Right a
            | otherwise = decMod a b >>= loop b
      g <- loop x y
      decRescale sc (decAbs g)

widthBucket :: [Expression] -> [String] -> IO Expression
widthBucket args origins = do
  when (length args /= 4) $ throwIO (missing "width_bucket")
  let floating = any (isFloat . exType) (take 3 args)
  forM_ (zip (take 3 args) origins) $ \(e, o) -> unless (o == "unknown") $ do
    let t = exType e
    when (floating && not (isFloat t) && o `notElem` ["integer_literal", "decimal_literal"]) $ throwIO (missing "width_bucket")
    unless (isFloat t || isInteger t || tKind t == KDecimal) $ throwIO (missing "width_bucket")
  unless (isInteger (exType (args !! 3)) || origins !! 3 == "unknown") $ throwIO (missing "width_bucket")
  pure $ mkExpr tI32 $ \m -> do
    operation m
    -- every argument is evaluated before a NULL one yields NULL (functions.md §3)
    vs <- mapM (\e -> exRun e m) args
    r <-
      if any isNull vs
        then pure Nothing
        else Just <$> mapM (\(i, v) -> if i < (3 :: Int) && floating then castPure v tF64 else pure v) (zip [0 ..] vs)
    case r of
      Nothing -> pure (nullOf tI32)
      Just [op, lo, hi, cnt] -> do
        let count = intOf cnt
        when (count <= 0) $ throwIO (bucketError "count must be greater than zero")
        n <- if floating then bucketFloat (floatOf op) (floatOf lo) (floatOf hi) count else bucketDecimal (decOfV op) (decOfV lo) (decOfV hi) count
        pure (vInt tI32 n)
      Just _ -> throwIO (sqlError "XX000" "width_bucket arity")
  where
    bucketError = sqlError "2201G"
    beyond c = if c == maxBound then c else c + 1
    bucketFloat op lo hi count
      | isNaN op || isNaN lo || isInfinite lo || isNaN hi || isInfinite hi || lo == hi = throwIO (bucketError "lower and upper bounds must be finite")
      | lo < hi && op < lo = pure 0
      | lo < hi && op >= hi = pure (beyond count)
      | lo > hi && op > lo = pure 0
      | lo > hi && op <= hi = pure (beyond count)
      | otherwise = do
          let fraction = if isInfinite (hi - lo) then (op / 2 - lo / 2) / (hi / 2 - lo / 2) else (op - lo) / (hi - lo)
              bucket = fromInteger (floor (fraction * fromIntegral count)) :: Double
          pure (if bucket >= fromIntegral count then count else floor bucket + 1)
    bucketDecimal op lo hi count = do
      let dir = compare lo hi
      when (dir == EQ) $ throwIO (bucketError "lower bound cannot equal upper bound")
      let early
            | dir == LT && op < lo = Just 0
            | dir == LT && op >= hi = Just (beyond count)
            | dir == GT && op > lo = Just 0
            | dir == GT && op <= hi = Just (beyond count)
            | otherwise = Nothing
      case early of
        Just v -> pure v
        Nothing -> do
          let (num0, den) = if dir == LT then (decAddUncapped op (decNegate lo), decAddUncapped hi (decNegate lo)) else (decAddUncapped lo (decNegate op), decAddUncapped lo (decNegate hi))
              num = decMultiplyInternal num0 (decFromInteger (toInteger count)) (dScale num0)
              search l r
                | r - l <= 1 = l
                | otherwise =
                    let mid = l + (r - l) `div` 2
                        p = decMultiplyInternal den (decFromInteger (toInteger mid)) (dScale den)
                     in if p <= num then search mid r else search l mid
          pure (search 0 count + 1)

-- Exact-numeric transcendental functions (DecimalFunctions) ------------------------------------

decStep :: Meter -> Int -> Bool -> [Decimal] -> IO ()
decStep m scale sqrtStep ops = do
  let digits = 32 + toInteger (abs scale) + sum [toInteger (decPrecision d) + toInteger (dScale d) | d <- ops]
      groups = (digits + 3) `div` 4
      work0 = satMul (clampI groups) (clampI groups)
      work = if sqrtStep then satMul work0 (fromIntegral (bitLen digits)) else work0
  charge m (satMul costDecimalTranscend work)
  guard m
  scalarReserve m (satMul 8 (clampI digits))
  where
    clampI v = if v > toInteger (maxBound :: Int64) then maxBound else fromInteger v
    bitLen v = length (takeWhile (> 0) (iterate (`div` 2) v))

dOne, dTwo, dTen, dLower, dUpper :: Decimal
dOne = decFromInteger 1
dTwo = decFromInteger 2
dTen = decFromInteger 10
dLower = Decimal 9 1
dUpper = Decimal 11 1

estimateD :: Decimal -> Double
estimateD d = read (fixup (decRender d))
  where
    fixup s@('-' : '.' : _) = "-0" ++ drop 1 s
    fixup s@('.' : _) = '0' : s
    fixup s = s

displayScale :: Int -> [Decimal] -> Int
displayScale weight ds = min 1000 (maximum (max (16 - weight) 0 : map dScale ds))

positiveLog :: Decimal -> IO ()
positiveLog d = do
  when (decIsZero d) $ throwIO (sqlError "2201E" "cannot take logarithm of zero")
  when (decIsNegative d) $ throwIO (sqlError "2201E" "cannot take logarithm of a negative number")

divI :: Decimal -> Decimal -> Int -> IO Decimal
divI a b s = throwR (decDivInternal a b s)

decSqrt :: Decimal -> Meter -> IO Decimal
decSqrt v m = do
  decStep m 0 False [v]
  let scale = min maxPrecision (max (max (16 - (decBase10000Weight v * 2 + 1)) (dScale v)) 0)
  when (decIsNegative v) $ throwIO (sqlError "2201F" "cannot take square root of a negative number")
  unless (decIsZero v) $ decStep m scale True [v]
  r <- throwR (decSqrtAtScale scale v)
  throwR (decChecked r)

rootD :: Decimal -> Int -> Meter -> IO Decimal
rootD v scale m = do
  unless (decIsZero v) $ decStep m scale True [v]
  throwR (decSqrtAtScale scale v)

decExp :: Decimal -> Meter -> IO Decimal
decExp v m = do
  decStep m 0 False [v]
  let w = max (-2000) (min 2000 (estimateD v * 0.434294481903252))
  r <- exponential v (displayScale (truncate w) [v]) m
  throwR (decChecked r)

exponential :: Decimal -> Int -> Meter -> IO Decimal
exponential v scale m = do
  decStep m scale False [v]
  let est = estimateD v
  if abs est >= 6000
    then if est > 0 then throwIO (overflow "numeric value out of range") else pure (decZero (max scale 0))
    else do
      let weight = truncate (est * 0.434294481903252) :: Int
          halvings e h = if abs e > 0.01 then halvings (e / 2) (h + 1) else h :: Int
          halves = halvings est 0
      x <- if halves == 0 then pure v else divI v (decFromInteger (2 ^ halves)) (dScale v + halves)
      let significant = max (1 + weight + scale + truncate (fromIntegral halves * 0.301029995663981 :: Double)) 0 + 8
          local = significant - 1
      t0 <- divI (decMultiplyInternal x x local) dTwo local
      let series result term den
            | decIsZero term = pure result
            | otherwise = do
                decStep m local False [result, term, x]
                let result' = decAddUncapped result term
                term' <- divI (decMultiplyInternal term x local) (decFromInteger (den + 1)) local
                series result' term' (den + 1)
      r0 <- series (decAddUncapped dOne x) t0 2
      let square r i
            | i >= halves = pure r
            | otherwise = do
                decStep m scale False [r]
                square (decMultiplyInternal r r (max (significant - decBase10000Weight r * 8) 0)) (i + 1)
      r1 <- square r0 0
      pure (decRoundInternal scale r1)

logarithm :: Decimal -> Int -> Meter -> IO Decimal
logarithm v scale m = do
  decStep m scale False [v]
  let reduce x factor roots
        | x <= dLower || x >= dUpper = do
            x' <- rootD x (scale - decBase10000Weight x * 2 + 8) m
            reduce x' (decMultiplyInternal factor dTwo 0) (roots + 1)
        | otherwise = pure (x, factor, roots)
  (x, factor, roots) <- reduce v dTwo (0 :: Int)
  let local = scale + truncate (fromIntegral (roots + 1) * 0.301029995663981 :: Double) + 8
  r0 <- divI (decAddUncapped x (decNegate dOne)) (decAddUncapped x dOne) local
  let sq = decMultiplyInternal r0 r0 local
      series result power den = do
        decStep m local False [result, power, sq]
        let den' = den + 2
            power' = decMultiplyInternal power sq local
        term <- divI power' (decFromInteger den') local
        if decIsZero term
          then pure result
          else do
            let result' = decAddUncapped result term
            if decBase10000Weight term < decBase10000Weight result' - local * 2 `div` 4
              then pure result'
              else series result' power' den'
  r <- series r0 r0 1
  pure (decMultiplyInternal r factor scale)

logarithmWeight :: Decimal -> Meter -> IO Int
logarithmWeight v m
  | v >= dLower && v <= dUpper = do
      let d = decAddUncapped v (decNegate dOne)
      pure (if decIsZero d then 0 else decPrecision d - 1 - dScale d)
  | otherwise = do
      l <- logarithm v 20 m
      if decIsZero l
        then pure 0
        else do
          let w = decPrecision l - 1 - dScale l
          pure (if w < 0 then w + 1 else w)

decLn :: Decimal -> Meter -> IO Decimal
decLn v m = do
  decStep m 0 False [v]
  positiveLog v
  w <- logarithmWeight v m
  r <- logarithm v (displayScale w [v]) m
  throwR (decChecked r)

decLog10 :: Decimal -> Meter -> IO Decimal
decLog10 v m = do
  decStep m 0 False [v]
  decLog dTen v m

decLog :: Decimal -> Decimal -> Meter -> IO Decimal
decLog base v m = do
  decStep m 0 False [base, v]
  positiveLog base
  positiveLog v
  bw <- logarithmWeight base m
  vw <- logarithmWeight v m
  let weight = vw - bw
      scale = displayScale weight [base, v]
  bl <- logarithm base (max (scale + weight - bw + 8) 0) m
  vl <- logarithm v (max (scale + weight - vw + 8) 0) m
  r <- divI vl bl scale
  throwR (decChecked r)

decPower :: Decimal -> Decimal -> Meter -> IO Decimal
decPower base0 ex m = do
  decStep m 0 False [base0, ex]
  when (decIsZero base0 && decIsNegative ex) $ throwIO (sqlError "2201F" "zero raised to a negative power is undefined")
  integral <- throwR (decTruncate 0 ex)
  let isInt = integral == ex
  if isInt && ex >= decFromInteger (-2147483648) && ex <= decFromInteger 2147483647
    then do
      n <- throwR (decToIntegerExact ex)
      integerPower base0 (fromInteger n) (dScale ex) m
    else
      if decIsZero base0
        then pure (decZero 16)
        else do
          negative <-
            if decIsNegative base0
              then do
                unless isInt $ throwIO (sqlError "2201F" "a negative number raised to a non-integer power yields a complex result")
                let digits = decCoefficientDigits integral
                pure (odd (ord (last digits) - ord '0'))
              else pure False
          let base = decAbs base0
          lw <- logarithmWeight base m
          let local0 = max (8 - lw) 0
          l0 <- logarithm base local0 m
          let lg0 = decMultiplyInternal l0 ex local0
              est = estimateD lg0
          if abs est > 6020
            then if est > 0 then throwIO (overflow "numeric value out of range") else pure (decZero 1000)
            else do
              let weight = truncate (est * 0.434294481903252) :: Int
                  scale = displayScale weight [base, ex]
                  local = max (max (scale + weight) 0 - lw + 8) 0
              l1 <- logarithm base local m
              r <- exponential (decMultiplyInternal l1 ex local) scale m
              throwR (decChecked (if negative then decNegate r else r))

integerPower :: Decimal -> Int -> Int -> Meter -> IO Decimal
integerPower base ex exScale m = do
  est <-
    if decIsZero base
      then pure 0
      else do
        a <- logarithm (decAbs base) 30 m
        b <- logarithm dTen 30 m
        l <- divI a b 30
        pure (estimateD (decMultiplyInternal l (decFromInteger (toInteger ex)) (dScale l)))
  when (est > 131072) $ throwIO (overflow "numeric value out of range")
  if est + 1 < -1000
    then pure (decZero 1000)
    else do
      let weight = truncate est :: Int
          scale = min 1000 (max (displayScale weight [base]) exScale)
      case ex of
        0 -> pure (decRoundInternal scale dOne)
        1 -> pure (decRoundInternal scale base)
        -1 -> divI dOne base scale >>= throwR . decChecked
        2 -> throwR (decChecked (decMultiplyInternal base base scale))
        _
          | decIsZero base -> pure (decZero scale)
          | otherwise -> do
              let mask0 = abs (toInteger ex)
              g <- logarithm (decFromInteger mask0) 12 m
              gi <- throwR (decTruncate 0 g >>= decToIntegerExact)
              let significant = 1 + scale + weight + fromInteger gi + 8
                  loop mask product result
                    | mask == 0 = pure (result, False)
                    | otherwise = do
                        decStep m scale False [product, result]
                        let l1 = max (min (significant - 8 * decBase10000Weight product) (2 * dScale product)) 0
                            product' = decMultiplyInternal product product l1
                            result'
                              | odd mask =
                                  let l2 = max (min (significant - 4 * (decBase10000Weight product' + decBase10000Weight result)) (dScale product' + dScale result)) 0
                                   in decMultiplyInternal product' result l2
                              | otherwise = result
                        if decBase10000Weight product' > 32767 || decBase10000Weight result' > 32767
                          then if ex > 0 then throwIO (overflow "numeric value out of range") else pure (decZero 0, True)
                          else loop (mask `div` 2) product' result'
              (r, overflowed) <- loop (mask0 `div` 2) base (if odd mask0 then base else dOne)
              out <- if ex < 0 && not overflowed then divI dOne r scale else pure (decRoundInternal scale r)
              throwR (decChecked out)

_unusedF :: (Int -> Int -> Int, Maybe Int -> Bool)
_unusedF = (xor, isNothing)
