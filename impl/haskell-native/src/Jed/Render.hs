-- | Value output forms (types.md §5 "Casting to text", conformance.md §1 rendering): the text a
-- result cell shows. timestamptz renders in the session zone (timezones.md §9.5).
module Jed.Render
  ( renderValue
  , renderFloat
  , renderInterval
  , renderUuid
  , renderBytea
  , renderJson
  , quoteJsonString
  , renderArray
  , renderRange
  , renderComposite
  ) where

import qualified Data.ByteString as B
import Data.Bits (shiftR, (.&.))
import Data.Char (isSpace, toLower)
import Data.Int (Int64)
import Data.Word (Word64)
import GHC.Float (castDoubleToWord64, castFloatToWord32, castWord32ToFloat, castWord64ToDouble, double2Float, float2Double)
import Jed.Decimal
import Jed.JsonTypes
import Jed.Temporal
import Jed.Types
import Jed.Value
import Jed.Zone
import Numeric (showHex)

renderValue :: Zone -> Value -> String
renderValue zone v = case vDatum v of
  -- a host value renders by its type's output (host-types.md §3)
  _ | isHost (vType v), not (isNull v) -> hostOutput v
  DNull -> "NULL"
  DBool b -> if b then "true" else "false"
  DInt n -> show n
  DFloat d -> renderFloat (tKind (vType v) == KF32) d
  DText s -> s
  DDec d -> decRender d
  DBytes b -> renderBytea b
  DUuid h l -> renderUuid h l
  DEnum l _ -> l
  DDate d -> renderDate d
  DTs u
    | tKind (vType v) == KTimestamptz -> renderTstz zone u
    | tKind (vType v) == KTime -> renderTime u
    | otherwise -> renderTimestamp u False
  DInterval i -> renderInterval i
  DJson s -> s
  DJsonb j -> renderJson j
  DJsonpath p -> jpCanonical p
  DArray a -> renderArray zone a
  DRange r -> renderRange zone r
  DRow fs -> renderComposite zone fs

renderTstz :: Zone -> Int64 -> String
renderTstz zone instant
  | tsInfinite instant = renderTimestamp instant True
  | otherwise = case toLocal zone instant of
      Left _ -> renderTimestamp instant True
      Right local ->
        let text0 = renderTimestamp local False
            (text, era) = if " BC" `isSuffix` text0 then (take (length text0 - 3) text0, " BC") else (text0, "")
            off = offSeconds (offsetAt zone instant)
            m = abs off
            p2 x = let s = show x in replicate (2 - length s) '0' ++ s
            sfx =
              (if off < 0 then "-" else "+")
                ++ p2 (m `div` 3600)
                ++ (if m `mod` 3600 /= 0 then ":" ++ p2 (m `div` 60 `mod` 60) else "")
                ++ (if m `mod` 60 /= 0 then ":" ++ p2 (m `mod` 60) else "")
         in text ++ sfx ++ era
  where
    isSuffix a b = reverse a == take (length a) (reverse b)

renderBytea :: B.ByteString -> String
renderBytea b = "\\x" ++ concatMap hex2 (B.unpack b)
  where
    hex2 w = let s = showHex w "" in if length s == 1 then '0' : s else s

renderUuid :: Word64 -> Word64 -> String
renderUuid h l =
  let hx w = let s = showHex w "" in replicate (16 - length s) '0' ++ s
      s = hx h ++ hx l
   in take 8 s ++ "-" ++ take 4 (drop 8 s) ++ "-" ++ take 4 (drop 12 s) ++ "-" ++ take 4 (drop 16 s) ++ "-" ++ drop 20 s

renderInterval :: Interval -> String
renderInterval (Interval months days micros) =
  let parts0 = []
      (p1, n1) = part parts0 (months `quot` 12) "year" False
      (p2, n2) = part p1 (months `rem` 12) "mon" n1
      (p3, n3) = part p2 days "day" n2
      timeNeeded = micros /= 0 || null p3
      timePart
        | not timeNeeded = []
        | otherwise =
            let sign = if micros < 0 then "-" else if n3 then "+" else ""
                mag = abs (toInteger micros)
                secs = mag `div` 1000000
                frac = mag `mod` 1000000
                p2' x = let s = show x in replicate (2 - length s) '0' ++ s
                fracS = if frac /= 0 then "." ++ reverse (dropWhile (== '0') (reverse (let s = show frac in replicate (6 - length s) '0' ++ s))) else ""
             in [sign ++ p2' (secs `div` 3600) ++ ":" ++ p2' (secs `div` 60 `mod` 60) ++ ":" ++ p2' (secs `mod` 60) ++ fracS]
   in unwords (p3 ++ timePart)
  where
    part acc 0 _ neg = (acc, neg)
    part acc v unit neg =
      let s = (if v > 0 && neg then "+" else "") ++ show v ++ " " ++ unit ++ (if v /= 1 then "s" else "")
       in (acc ++ [s], v < 0)

-- | PostgreSQL float text: the shortest decimal strictly inside the rounding interval.
renderFloat :: Bool -> Double -> String
renderFloat narrow number
  | isNaN number = "NaN"
  | isInfinite number = if number > 0 then "Infinity" else "-Infinity"
  | number == 0 = if isNegativeZero number then "-0" else "0"
  | otherwise =
      let negative = number < 0
          mag = abs number
          Right value = decFromDoubleExact mag
          prev = if narrow then float2Double (nextDownF (double2Float mag)) else nextDownD mag
          nxt = if narrow then float2Double (nextUpF (double2Float mag)) else nextUpD mag
          Right prevD = decFromDoubleExact prev
          half = Decimal 5 1
          mid a b = decMulUncapped (decAddUncapped a b) half
          lowerB = mid value prevD
          upperB =
            if isInfinite nxt
              then decAddUncapped value (decMulUncapped (decAddUncapped value (decNegate prevD)) half)
              else let Right nd = decFromDoubleExact nxt in mid value nd
          digits = decCoefficientDigits value
          expo = length digits - dScale value - 1
          try count
            | count > (if narrow then 9 else 17) = "?"
            | otherwise =
                let tk = min count (length digits)
                    coef = take tk digits ++ replicate (count - tk) '0'
                    power = expo + 1 - count
                    down = mkDec (read coef) power
                    up = decAddUncapped down (mkDec 1 power)
                    fits x = x > lowerB && x < upperB
                    df = fits down
                    uf = fits up
                 in if not df && not uf
                      then try (count + 1)
                      else
                        let chosen
                              | df && uf =
                                  let dist = compare (decAddUncapped value (decNegate down)) (decAddUncapped up (decNegate value))
                                   in if dist == GT || (dist == EQ && odd (read [last coef] :: Int)) then up else down
                              | df = down
                              | otherwise = up
                         in (if negative then "-" else "") ++ layout chosen
   in try 1
  where
    mkDec c p = if p >= 0 then Decimal (c * 10 ^ p) 0 else Decimal c (negate p)
    layout d =
      let ds0 = decCoefficientDigits d
          ex = length ds0 - dScale d - 1
          ds = let t = reverse (dropWhile (== '0') (reverse ds0)) in if null t then "0" else t
       in if ex >= -4 && ex < (if narrow then 6 else 15)
            then
              let point = ex + 1
               in if point <= 0
                    then "0." ++ replicate (negate point) '0' ++ ds
                    else if point >= length ds then ds ++ replicate (point - length ds) '0' else take point ds ++ "." ++ drop point ds
            else
              let pw = show (abs ex)
               in take 1 ds ++ (if length ds > 1 then "." ++ drop 1 ds else "") ++ "e" ++ (if ex < 0 then "-" else "+") ++ (if length pw < 2 then "0" else "") ++ pw

nextUpD, nextDownD :: Double -> Double
nextUpD x = let w = castDoubleToWord64 x in if x >= 0 then castW (w + 1) else castW (w - 1)
nextDownD x = let w = castDoubleToWord64 x in if x > 0 then castW (w - 1) else castW (w + 1)

castW :: Word64 -> Double
castW = castWord64ToDouble

nextUpF, nextDownF :: Float -> Float
nextUpF x = let w = castFloatToWord32 x in if x >= 0 then castWord32ToFloat (w + 1) else castWord32ToFloat (w - 1)
nextDownF x = let w = castFloatToWord32 x in if x > 0 then castWord32ToFloat (w - 1) else castWord32ToFloat (w + 1)

renderJson :: Json -> String
renderJson = \case
  JNull -> "null"
  JBool b -> if b then "true" else "false"
  JNumber d -> decRender d
  JString s -> quoteJsonString s
  JArray xs -> "[" ++ joinWith ", " (map renderJson xs) ++ "]"
  JObject ms -> "{" ++ joinWith ", " [quoteJsonString k ++ ": " ++ renderJson v | (k, v) <- ms] ++ "}"

joinWith :: String -> [String] -> String
joinWith _ [] = ""
joinWith sep (x : xs) = x ++ concatMap (sep ++) xs

quoteJsonString :: String -> String
quoteJsonString s = "\"" ++ concatMap esc s ++ "\""
  where
    esc c = case c of
      '"' -> "\\\""
      '\\' -> "\\\\"
      '\b' -> "\\b"
      '\f' -> "\\f"
      '\n' -> "\\n"
      '\r' -> "\\r"
      '\t' -> "\\t"
      _
        | fromEnum c < 32 ->
            let n = fromEnum c in "\\u00" ++ [hexDigit (n `shiftR` 4), hexDigit (n .&. 15)]
        | otherwise -> [c]
    hexDigit n = "0123456789abcdef" !! n

-- | array_out: element text, booleans as t/f, quoted when needed, NULL bare.
renderArray :: Zone -> SqlArr -> String
renderArray zone (SqlArr dims lowers elems)
  | null dims = "{}"
  | otherwise =
      let explicit = any (/= 1) lowers
          prefix = if explicit then concat ["[" ++ show l ++ ":" ++ show (toInteger l + toInteger d - 1) ++ "]" | (l, d) <- zip lowers dims] ++ "=" else ""
       in prefix ++ fst (go dims elems)
  where
    go [] es = ("", es)
    go (d : rest) es =
      let step (acc, xs) _ =
            if null rest
              then case xs of
                (x : xs') -> (acc ++ [element x], xs')
                [] -> (acc, [])
              else let (s, xs') = go rest xs in (acc ++ [s], xs')
          (parts, remaining) = foldl step ([], es) [1 .. d]
       in ("{" ++ joinWith "," parts ++ "}", remaining)
    element x
      | isNull x = "NULL"
      | otherwise =
          let text = case vDatum x of
                DBool b | not (isHost (vType x)) -> if b then "t" else "f"
                _ -> renderValue zone x
              quoted = null text || map toLower text == "null" || any (`elem` (",{}\"\\ \t\n\r\f\v" :: String)) text
              body = concatMap (\c -> if c == '"' || c == '\\' then ['\\', c] else [c]) text
           in if quoted then "\"" ++ body ++ "\"" else body

renderRange :: Zone -> SqlRange -> String
renderRange zone r
  | rgEmpty r = "empty"
  | otherwise =
      (if rgLowerInc r then "[" else "(")
        ++ endpoint (rgLower r)
        ++ ","
        ++ endpoint (rgUpper r)
        ++ (if rgUpperInc r then "]" else ")")
  where
    endpoint Nothing = ""
    endpoint (Just v) =
      let text = renderValue zone v
          quote = null text || any (\c -> c `elem` (",[]()\"\\" :: String) || isSpace c) text
       in if quote then "\"" ++ concatMap (\c -> if c == '\\' then "\\\\" else if c == '"' then "\"\"" else [c]) text ++ "\"" else text

renderComposite :: Zone -> [Value] -> String
renderComposite zone fs = "(" ++ joinWith "," (map field fs) ++ ")"
  where
    field f
      | isNull f = ""
      | otherwise =
          let text = case vDatum f of
                DBool b | not (isHost (vType f)) -> if b then "t" else "f"
                _ -> renderValue zone f
              quote = null text || any (\c -> c `elem` (",()\"\\" :: String) || isSpace c) text
              body = if quote then concatMap (\c -> if c == '"' || c == '\\' then [c, c] else [c]) text else text
           in if quote then "\"" ++ body ++ "\"" else body
