-- | Session settings and per-session state (spec/design/session.md, api.md).
module Jed.Session
  ( Session (..)
  , Settings (..)
  , defaultSettings
  , newSessionState
  ) where

import Data.IORef
import Data.Int (Int64)
import qualified Data.Map.Strict as M
import Jed.Meter
import Jed.Zone

data Settings = Settings
  { stMaxCost :: Int64
  , stMaxScalarBytes :: Int64
  , stMaxQueryMemory :: Int64
  , stWorkMem :: Int64
  , stMaxSqlLength :: Int64
  , stMaxTempStorage :: Int64
  , stZone :: Zone
  , stZoneName :: String
  , stVariables :: M.Map String String
  , stAllowDdl :: Bool
  , stAllowTempDdl :: Maybe Bool
  , stDefaultPrivileges :: [String]
  , stGrants :: [(String, [String])]
  , stRevokes :: [(String, [String])]
  }

defaultSettings :: Settings
defaultSettings =
  Settings
    { stMaxCost = 0
    , stMaxScalarBytes = 0
    , stMaxQueryMemory = 0
    , stWorkMem = 268435456
    , stMaxSqlLength = 1048576
    , stMaxTempStorage = 1073741824
    , stZone = utcZone
    , stZoneName = "UTC"
    , stVariables = M.empty
    , stAllowDdl = True
    , stAllowTempDdl = Nothing
    , stDefaultPrivileges = ["select", "insert", "update", "delete"]
    , stGrants = []
    , stRevokes = []
    }

data Session = Session
  { sesSettings :: IORef Settings
  , sesCost :: SessionCost
  , sesLastVal :: IORef (Maybe Int64)
  , sesSeqCurrent :: IORef (M.Map String Int64)
  }

newSessionState :: IO Session
newSessionState = Session <$> newIORef defaultSettings <*> newSessionCost <*> newIORef Nothing <*> newIORef M.empty
