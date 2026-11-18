-- | JSON trees (json.md) and compiled jsonpath programs (jsonpath.md). Behavior lives in
-- Jed.Json / Jed.JsonPath; these are the shared shapes values carry.
module Jed.JsonTypes
  ( Json (..)
  , jsonKindOrd
  , JsonPath (..)
  , JPBody (..)
  , JPExpr (..)
  , JPAcc (..)
  , JPPred (..)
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

-- | A compiled jsonpath (jsonpath.md §2): its mode, body, and canonical text.
data JsonPath = JsonPath {jpStrict :: Bool, jpBody :: JPBody, jpCanonical :: String}
  deriving (Show)

data JPBody = BodyExpr JPExpr | BodyPred JPPred
  deriving (Show)

data JPExpr
  = JPRoot
  | JPCurrent
  | JPLast
  | JPVar String
  | JPLit Json
  | JPParen JPExpr
  | JPBin String JPExpr JPExpr
  | JPUn String JPExpr
  | JPPredVal JPPred -- ^ a parenthesized predicate used as an item (its truth value)
  | JPPath JPExpr [JPAcc]
  deriving (Show)

data JPAcc
  = AMember String
  | AWildMember
  | AWildElem
  | AAny Int Int -- ^ level bounds; -1 = last
  | ASubs [(JPExpr, Maybe JPExpr)]
  | AMethod String [Json]
  | AFilter JPPred
  deriving (Show)

data JPPred
  = POr JPPred JPPred
  | PAnd JPPred JPPred
  | PNot JPPred
  | PCmp String JPExpr JPExpr
  | PExists JPExpr
  | PUnknown JPPred
  | PStarts JPExpr (Either String String) -- ^ a string literal, or a variable name
  | PLike JPExpr String String -- ^ pattern, canonical flags
  deriving (Show)

instance Eq JsonPath where
  a == b = jpCanonical a == jpCanonical b
