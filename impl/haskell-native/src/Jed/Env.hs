-- | One explicit, immutable Environment holding every outside input except storage
-- (spec/design/environment.md): time-zone data, Unicode data, host functions, entropy, clock.
module Jed.Env
  ( Environment (..)
  , emptyEnvironment
  , envZone
  , envCollation
  ) where

import qualified Data.ByteString as B
import Data.Int (Int64)
import Jed.Collation
import Jed.Error
import Jed.Host
import Jed.Zone

data Environment = Environment
  { envTimeZones :: [TzData]
  , envCollations :: [(String, Collation)]
  , envRandom :: Int -> IO B.ByteString
  , envClock :: IO Int64
  , envHost :: HostRegistry -- ^ host types, functions, casts, operators, opclasses (host-types.md)
  }

emptyEnvironment :: Environment
emptyEnvironment = Environment [] [] (\n -> pure (B.replicate n 0)) (pure 0) emptyRegistry

envZone :: Environment -> String -> Bool -> Result Zone
envZone env name iso = do
  b <- builtinZone name iso
  case b of
    Just z -> Right z
    Nothing -> case [z | d <- envTimeZones env, Just z <- [zoneNamed d name]] of
      (z : _) -> Right z
      [] -> Left (sqlError "22023" ("time zone \"" ++ name ++ "\" not recognized"))

envCollation :: Environment -> String -> Result Collation
envCollation env name
  | name == "C" = Right collationC
  | otherwise = case lookup name (envCollations env) of
      Just c -> Right c
      Nothing -> Left (sqlError "42704" ("collation \"" ++ name ++ "\" for encoding \"UTF8\" does not exist"))
