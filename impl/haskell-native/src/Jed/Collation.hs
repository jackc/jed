-- | Linguistic collations (spec/design/collation.md). `C` is code-point order; UCA collations are
-- compiled from a host-loaded JUCD bundle (implemented in Jed.Uca).
module Jed.Collation
  ( Collation (..)
  , collationC
  , isC
  ) where

data Collation = Collation
  { colName :: String
  , colSortKey :: Maybe (String -> [Int]) -- ^ Nothing for C (byte order)
  , colDeterministic :: Bool
  , colCodepointCost :: Bool
  }

instance Show Collation where
  show c = "Collation " ++ colName c

collationC :: Collation
collationC = Collation "C" Nothing True False

isC :: Collation -> Bool
isC c = colName c == "C"
