-- | JSON trees (json.md) and compiled jsonpath programs (jsonpath.md). Behavior lives in
-- Jed.Json / Jed.JsonPath; these are the shared shapes values carry.
module Jed.JsonTypes
  ( Json (..)
  , jsonKindOrd
  , JPNode (..)
  , JsonPath (..)
  ) where

import Jed.Decimal

data Json
  = JNull
  | JString String
  | JNumber Decimal
  | JBool Bool
  | JArray [Json]
  | JObject [(String, Json)]
  deriving (Eq, Show)

-- | NULL < STRING < NUMBER < BOOLEAN < ARRAY < OBJECT (the jsonb kind order).
jsonKindOrd :: Json -> Int
jsonKindOrd = \case
  JNull -> 0
  JString _ -> 1
  JNumber _ -> 2
  JBool _ -> 3
  JArray _ -> 4
  JObject _ -> 5

data JPNode = JPNode {jpKind :: String, jpText :: String, jpArgs :: [JPNode]}
  deriving (Eq, Show)

data JsonPath = JsonPath {jpStrict :: Bool, jpRoot :: JPNode, jpCanonical :: String}
  deriving (Show)

instance Eq JsonPath where
  a == b = jpCanonical a == jpCanonical b
