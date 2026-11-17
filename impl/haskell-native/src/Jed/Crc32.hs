-- | CRC-32 (IEEE 802.3, reflected 0xEDB88320) — page/manifest checksums and JTZ/JUCD bundles.
module Jed.Crc32 (crc32, crc32Update) where

import Data.Array.Unboxed
import Data.Bits (complement, shiftR, xor, (.&.))
import qualified Data.ByteString as B
import Data.Word (Word32)

table :: UArray Word32 Word32
table = listArray (0, 255) [entry n | n <- [0 .. 255]]
  where
    entry n = iterate step n !! 8
    step c = if c .&. 1 /= 0 then 0xEDB88320 `xor` (c `shiftR` 1) else c `shiftR` 1

crc32Update :: Word32 -> B.ByteString -> Word32
crc32Update c0 = complement . B.foldl' f (complement c0)
  where
    f c b = (table ! ((c `xor` fromIntegral b) .&. 0xff)) `xor` (c `shiftR` 8)

crc32 :: B.ByteString -> Word32
crc32 = crc32Update 0
