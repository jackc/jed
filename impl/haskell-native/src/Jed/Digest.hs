-- | The digest functions (spec/design/string-functions.md §4): MD5 and SHA-2 from `crypton`, the
-- vetted library this core uses under CLAUDE.md §14 clause 3 — never a hand-rolled algorithm.
module Jed.Digest
  ( md5Hex
  , shaDigest
  ) where

import qualified Crypto.Hash as H
import qualified Data.ByteArray as BA
import qualified Data.ByteString as B
import Numeric (showHex)

-- | The RFC 1321 digest as 32 lowercase hex digits.
md5Hex :: B.ByteString -> String
md5Hex b = concatMap hex2 (B.unpack (BA.convert (H.hashWith H.MD5 b)))
  where
    hex2 w = let s = showHex w "" in if length s == 1 then '0' : s else s

-- | A FIPS 180-4 digest as raw bytes, by the function name (sha224 / sha256 / sha384 / sha512).
shaDigest :: String -> B.ByteString -> Maybe B.ByteString
shaDigest name b = case name of
  "sha224" -> Just (BA.convert (H.hashWith H.SHA224 b))
  "sha256" -> Just (BA.convert (H.hashWith H.SHA256 b))
  "sha384" -> Just (BA.convert (H.hashWith H.SHA384 b))
  "sha512" -> Just (BA.convert (H.hashWith H.SHA512 b))
  _ -> Nothing
