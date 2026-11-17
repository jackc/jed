-- | UTF-8 helpers over strict ByteStrings. SQL text values are UTF-8 bytes; the `C` collation
-- is byte order, which for valid UTF-8 equals code-point order (types.md §11).
module Jed.Utf8
  ( encode
  , decode
  , utf8Length
  , charLength
  , valid
  ) where

import Data.Bits (shiftL, shiftR, (.&.), (.|.))
import qualified Data.ByteString as B
import qualified Data.ByteString.Internal as BI
import Data.Char (chr, ord)
import Data.Word (Word8)

encode :: String -> B.ByteString
encode = B.pack . concatMap encodeChar

encodeChar :: Char -> [Word8]
encodeChar c
  | n < 0x80 = [fromIntegral n]
  | n < 0x800 = [fromIntegral (0xc0 .|. shiftR n 6), cont n]
  | n < 0x10000 = [fromIntegral (0xe0 .|. shiftR n 12), cont (shiftR n 6), cont n]
  | otherwise = [fromIntegral (0xf0 .|. shiftR n 18), cont (shiftR n 12), cont (shiftR n 6), cont n]
  where
    n = ord c
    cont x = fromIntegral (0x80 .|. (x .&. 0x3f))

-- | Decode valid UTF-8 (callers validate input at the boundary).
decode :: B.ByteString -> String
decode = go . B.unpack
  where
    go [] = []
    go (b : r)
      | b < 0x80 = BI.w2c b : go r
      | b < 0xe0, (c1 : r') <- r = chr (shiftL (fi b .&. 0x1f) 6 .|. (fi c1 .&. 0x3f)) : go r'
      | b < 0xf0, (c1 : c2 : r') <- r = chr (shiftL (fi b .&. 0x0f) 12 .|. shiftL (fi c1 .&. 0x3f) 6 .|. (fi c2 .&. 0x3f)) : go r'
      | (c1 : c2 : c3 : r') <- r = chr (shiftL (fi b .&. 0x07) 18 .|. shiftL (fi c1 .&. 0x3f) 12 .|. shiftL (fi c2 .&. 0x3f) 6 .|. (fi c3 .&. 0x3f)) : go r'
      | otherwise = []
    fi :: Word8 -> Int
    fi = fromIntegral

utf8Length :: String -> Int
utf8Length = sum . map (\c -> let n = ord c in if n < 0x80 then 1 else if n < 0x800 then 2 else if n < 0x10000 then 3 else 4)

-- | Number of code points in valid UTF-8.
charLength :: B.ByteString -> Int
charLength = B.foldl' (\a b -> if b .&. 0xc0 == 0x80 then a else a + 1) 0

valid :: B.ByteString -> Bool
valid = go . B.unpack
  where
    go [] = True
    go (b : r)
      | b < 0x80 = go r
      | b >= 0xc2 && b < 0xe0 = case r of (c : r') | isC c -> go r'; _ -> False
      | b >= 0xe0 && b < 0xf0 = case r of
          (c1 : c2 : r')
            | isC c1 && isC c2 && not (b == 0xe0 && c1 < 0xa0) && not (b == 0xed && c1 >= 0xa0) -> go r'
          _ -> False
      | b >= 0xf0 && b < 0xf5 = case r of
          (c1 : c2 : c3 : r')
            | isC c1 && isC c2 && isC c3 && not (b == 0xf0 && c1 < 0x90) && not (b == 0xf4 && c1 >= 0x90) -> go r'
          _ -> False
      | otherwise = False
    isC c = c .&. 0xc0 == 0x80
