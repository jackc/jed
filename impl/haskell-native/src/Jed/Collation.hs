-- | Linguistic collations (spec/design/collation.md). `C` is code-point order; UCA collations are
-- compiled from a host-loaded JUCD bundle (implemented in Jed.Uca).
module Jed.Collation
  ( Collation (..)
  , collationC
  , isC
  , registerCollation
  , collatorFor
  ) where

import qualified Data.ByteString as B
import Data.IORef
import Jed.Error
import System.IO.Unsafe (unsafeDupablePerformIO, unsafePerformIO)

data Collation = Collation
  { colName :: String
  , colSortKey :: Maybe (String -> Result B.ByteString) -- ^ Nothing for C (byte order); 0A000 for an unmapped code point
  , colDeterministic :: Bool
  , colCodepointCost :: Bool
  }

instance Show Collation where
  show c = "Collation " ++ colName c

collationC :: Collation
collationC = Collation "C" Nothing True False

isC :: Collation -> Bool
isC c = colName c == "C"

-- | Loaded collations by name, for the pure key encoder (a collated key component is the UCA sort
-- key, encoding.md §2.12). A name means one collation for the process: a bundle pins its version.
{-# NOINLINE registry #-}
registry :: IORef [(String, Collation)]
registry = unsafePerformIO (newIORef [])

registerCollation :: Collation -> IO ()
registerCollation c = atomicModifyIORef' registry (\cs -> ((colName c, c) : filter ((/= colName c) . fst) cs, ()))

-- | The sort-key function of a loaded non-C collation.
collatorFor :: String -> Maybe (String -> Result B.ByteString)
collatorFor "C" = Nothing
collatorFor n = unsafeDupablePerformIO (readIORef registry) `seq` (lookup n (unsafeDupablePerformIO (readIORef registry)) >>= colSortKey)
{-# NOINLINE collatorFor #-}
