-- | The host registry (host-types.md, extensibility.md §4): host types, functions, casts, operators
-- and GiST operator classes, registered on the immutable Environment. Every entry is host code; the
-- engine reaches it only through these records.
module Jed.Host
  ( HostRegistry (..)
  , HostFunc (..)
  , HostCast (..)
  , CastContext (..)
  , HostOp (..)
  , HostGist (..)
  , HostAgg (..)
  , hostAggNames
  , emptyRegistry
  , hostTypeNamed
  , hostFuncsNamed
  , hostCastBetween
  , hostOpsFor
  , hostGistFor
  , implicitCastReaches
  ) where

import qualified Data.ByteString as B
import Jed.Types
import Jed.Value

-- | A host function (extensibility.md §4.2): its signature, declared cost and kernel. A kernel error
-- is (SQLSTATE, message).
data HostFunc = HostFunc
  { hfName :: String
  , hfArgs :: [SqlType]
  , hfResult :: SqlType
  , hfCost :: Int
  , hfImmutable :: Bool
  , hfKernel :: [Value] -> Either (String, String) Value
  }

data CastContext = CcExplicit | CcAssignment | CcImplicit
  deriving (Eq, Ord, Show)

-- | A registered cast (host-types.md §5.2), backed by a host function of one argument.
data HostCast = HostCast
  { hcSource :: SqlType
  , hcTarget :: SqlType
  , hcFunc :: HostFunc
  , hcContext :: CastContext
  }

-- | A host operator (host-types.md §6): a binary symbol bound to a two-argument host function.
data HostOp = HostOp
  { hoSymbol :: String
  , hoLeft :: SqlType
  , hoRight :: SqlType
  , hoFunc :: HostFunc
  }

-- | A host GiST operator class (host-types.md §7).
data HostGist = HostGist
  { hgType :: String
  , hgName :: String
  , hgOperators :: [(String, SqlType)]
  , hgLeafKey :: B.ByteString -> B.ByteString
  , hgUnion :: B.ByteString -> B.ByteString -> B.ByteString
  , hgConsistent :: B.ByteString -> String -> Value -> Bool
  }

-- | A host aggregate (extensibility.md §4.2.3): PostgreSQL's CREATE AGGREGATE with a strict
-- transition function. A step or final error is (SQLSTATE, message).
data HostAgg = HostAgg
  { haName :: String
  , haArgs :: [SqlType]
  , haState :: SqlType
  , haResult :: SqlType
  , haInitial :: Maybe Value -- ^ Nothing: no initial state (the first value is adopted)
  , haStep :: Value -> [Value] -> Either (String, String) Value -- ^ (non-NULL state, non-NULL args) → state, NULL allowed
  , haFinal :: Maybe (Value -> Either (String, String) Value)
  , haCost :: Int
  }

data HostRegistry = HostRegistry
  { hrTypes :: [SqlType]
  , hrFuncs :: [HostFunc]
  , hrCasts :: [HostCast]
  , hrOps :: [HostOp]
  , hrPrefixes :: [(String, HostFunc)]
  , hrGist :: [HostGist]
  , hrAggs :: [HostAgg]
  }

emptyRegistry :: HostRegistry
emptyRegistry = HostRegistry [] [] [] [] [] [] []

-- | The names a call is an aggregate by (extensibility.md §4.2.3: detection is syntactic).
hostAggNames :: HostRegistry -> [String]
hostAggNames r = map haName (hrAggs r)

hostTypeNamed :: HostRegistry -> String -> Maybe SqlType
hostTypeNamed r n = case [t | t <- hrTypes r, tName t == Just n] of
  (t : _) -> Just t
  [] -> Nothing

hostFuncsNamed :: HostRegistry -> String -> [HostFunc]
hostFuncsNamed r n = [f | f <- hrFuncs r, hfName f == n]

-- | The registered cast from one type to another, if any (types compared without typmods).
hostCastBetween :: HostRegistry -> SqlType -> SqlType -> Maybe HostCast
hostCastBetween r s t = case [c | c <- hrCasts r, sameType (hcSource c) s, sameType (hcTarget c) t] of
  (c : _) -> Just c
  [] -> Nothing

hostOpsFor :: HostRegistry -> String -> [HostOp]
hostOpsFor r sym = [o | o <- hrOps r, hoSymbol o == sym]

hostGistFor :: HostRegistry -> SqlType -> Maybe HostGist
hostGistFor r t = case [g | g <- hrGist r, tName t == Just (hgType g), isHost t] of
  (g : _) -> Just g
  [] -> Nothing

-- | A registered implicit cast from one type to another (host-types.md §5.2/§5.3).
implicitCastReaches :: HostRegistry -> SqlType -> SqlType -> Bool
implicitCastReaches r s t = maybe False ((== CcImplicit) . hcContext) (hostCastBetween r s t)

sameType :: SqlType -> SqlType -> Bool
sameType a b = withoutModifiers a == withoutModifiers b
