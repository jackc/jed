-- | The pinned LZ4 block codec (spec/fileformat/lz4.md): one hash-table greedy compressor and a
-- bounds-checked decoder. Byte-identical output across cores is part of the file format.
module Jed.Lz4 (lz4Compress, lz4Decompress) where

import Control.Monad (when)
import Control.Monad.ST
import Data.Array.ST
import Data.Array.Unboxed
import Data.Bits (shiftL, shiftR, (.&.), (.|.))
import qualified Data.ByteString as B
import qualified Data.ByteString.Builder as BB
import qualified Data.ByteString.Lazy as BL
import qualified Data.ByteString.Unsafe as BU
import Data.Int (Int32)
import Data.STRef
import Data.Word (Word32, Word8)

word32At :: B.ByteString -> Int -> Word32
word32At s i =
  fromIntegral (BU.unsafeIndex s i)
    .|. (fromIntegral (BU.unsafeIndex s (i + 1)) `shiftL` 8)
    .|. (fromIntegral (BU.unsafeIndex s (i + 2)) `shiftL` 16)
    .|. (fromIntegral (BU.unsafeIndex s (i + 3)) `shiftL` 24)

lz4Compress :: B.ByteString -> B.ByteString
lz4Compress src = BL.toStrict (BB.toLazyByteString (runST go))
  where
    n = B.length src
    limit = n - 12
    go :: ST s BB.Builder
    go = do
      tbl <- newArray (0, 4095) (-1) :: ST s (STUArray s Int Int)
      out <- newSTRef mempty
      anchorR <- newSTRef 0
      let loop pos
            | pos > limit = pure ()
            | otherwise = do
                let w = word32At src pos
                    h = fromIntegral ((fromIntegral (w * 0x9e3779b1) :: Word32) `shiftR` 20) :: Int
                cand <- readArray tbl h
                writeArray tbl h pos
                if cand >= 0 && pos - cand <= 65535 && word32At src cand == w
                  then do
                    let extend m = if pos + m < n - 5 && B.index src (cand + m) == B.index src (pos + m) then extend (m + 1) else m
                        match = extend 4
                    anchor <- readSTRef anchorR
                    let lits = pos - anchor
                        token = fromIntegral (min lits 15 `shiftL` 4 .|. min (match - 4) 15) :: Word8
                        off = pos - cand
                        b =
                          BB.word8 token
                            <> (if lits >= 15 then lenBytes (lits - 15) else mempty)
                            <> BB.byteString (B.take lits (B.drop anchor src))
                            <> BB.word8 (fromIntegral (off .&. 255))
                            <> BB.word8 (fromIntegral (off `shiftR` 8))
                            <> (if match >= 19 then lenBytes (match - 19) else mempty)
                    modifySTRef' out (<> b)
                    writeSTRef anchorR (pos + match)
                    loop (pos + match)
                  else loop (pos + 1)
      loop 0
      anchor <- readSTRef anchorR
      let lits = n - anchor
          final = BB.word8 (fromIntegral (min lits 15 `shiftL` 4)) <> (if lits >= 15 then lenBytes (lits - 15) else mempty) <> BB.byteString (B.drop anchor src)
      body <- readSTRef out
      pure (body <> final)
    lenBytes r
      | r >= 255 = BB.word8 255 <> lenBytes (r - 255)
      | otherwise = BB.word8 (fromIntegral r)

-- | Decode with every length and offset validated against the admitted bound.
lz4Decompress :: B.ByteString -> Int -> Either String B.ByteString
lz4Decompress block rawLength
  | rawLength < 0 = Left "LZ4 output length exceeds admitted bound"
  | otherwise = case validate of
      Left e -> Left e
      Right () -> Right (B.pack (elems (decodeArr)))
  where
    bl = B.length block
    byte i = fromIntegral (B.index block i) :: Int
    readLen i acc = if i >= bl then Left "truncated LZ4 length" else let e = byte i in if e == 255 then readLen (i + 1) (acc + 255) else Right (i + 1, acc + e)
    validate = walk 0 0
      where
        walk input written
          | input >= bl = Left "LZ4 block lacks final literal sequence"
          | otherwise = do
              let token = byte input
              (i1, lits) <- if token `shiftR` 4 == 15 then readLen (input + 1) 15 else Right (input + 1, token `shiftR` 4)
              when (lits > bl - i1 || lits > rawLength - written) (Left "LZ4 literal run exceeds bound")
              let i2 = i1 + lits
                  w2 = written + lits
              if i2 == bl
                then if w2 /= rawLength then Left "LZ4 output length mismatch" else Right ()
                else do
                  when (bl - i2 < 2) (Left "truncated LZ4 offset")
                  let off = byte i2 .|. (byte (i2 + 1) `shiftL` 8)
                  when (off == 0 || off > w2) (Left "invalid LZ4 offset")
                  (i3, ml) <- if token .&. 15 == 15 then readLen (i2 + 2) (15 + 4) else Right (i2 + 2, (token .&. 15) + 4)
                  when (ml > rawLength - w2) (Left "LZ4 match exceeds output bound")
                  walk i3 (w2 + ml)
    decodeArr :: UArray Int Word8
    decodeArr = runSTUArray $ do
      out <- newArray (0, max 0 rawLength - 1) 0
      let walk input written
            | input >= bl = pure ()
            | otherwise = do
                let token = byte input
                    (i1, lits) = either (const (bl, 0)) id (if token `shiftR` 4 == 15 then readLen (input + 1) 15 else Right (input + 1, token `shiftR` 4))
                mapM_ (\k -> writeArray out (written + k) (B.index block (i1 + k))) [0 .. lits - 1]
                let i2 = i1 + lits
                    w2 = written + lits
                if i2 >= bl
                  then pure ()
                  else do
                    let off = byte i2 .|. (byte (i2 + 1) `shiftL` 8)
                        (i3, ml) = either (const (bl, 0)) id (if token .&. 15 == 15 then readLen (i2 + 2) (15 + 4) else Right (i2 + 2, (token .&. 15) + 4))
                    mapM_ (\k -> readArray out (w2 + k - off) >>= writeArray out (w2 + k)) [0 .. ml - 1]
                    walk i3 (w2 + ml)
      walk 0 0
      pure out

_unusedI32 :: Int32
_unusedI32 = 0
