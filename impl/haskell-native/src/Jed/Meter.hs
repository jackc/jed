-- | The deterministic cost meter (spec/design/cost.md) and the logical query-memory account
-- (spec/design/memory.md). Charges are pre-order, LHS-before-RHS; a ceiling aborts at the exact
-- accrual that reaches it (54P01 statement, 54P02 session lifetime).
module Jed.Meter
  ( Meter (..)
  , SessionCost (..)
  , newSessionCost
  , newMeter
  , charge
  , guard
  , operation
  , chargeN
  , unmetered
  , scalarInput
  , scalarOutput
  , scalarReserve
  , memReserve
  , memRelease
  , memTryReserve
  , meterCost
  , statementTime
  , throwSql
  , satAdd
  , satMul
  ) where

import Control.Exception (finally, throwIO)
import Control.Monad (when)
import Data.IORef
import Data.Int (Int64)
import qualified Data.Map.Strict as M
import Jed.Env
import Jed.Error
import Jed.Gen.Costs
import Jed.Zone

-- | Session-lifetime accounting shared by every statement on one session.
data SessionCost = SessionCost
  { scLifetime :: IORef Int64
  , scLifetimeMax :: IORef Int64 -- ^ 0 = unlimited
  }

newSessionCost :: IO SessionCost
newSessionCost = SessionCost <$> newIORef 0 <*> newIORef 0

data Meter = Meter
  { mLimit :: !Int64 -- ^ 0 = unlimited
  , mAccrued :: IORef Int64
  , mCeilingHit :: IORef Int -- ^ 0 none, 1 statement, 2 lifetime
  , mUnmetered :: IORef Int
  , mSession :: SessionCost
  , mMemLimit :: !Int64 -- ^ 0 = unlimited
  , mMemUsed :: IORef Int64
  , mScalarLimit :: !Int64
  , mScalarUsed :: IORef Int64
  , mZone :: Zone
  , mEnv :: Environment
  , mStatementTime :: IORef (Maybe Int64)
  , mUuidCounter :: IORef Int
  , mVariables :: M.Map String String
  , mRegexCompiles :: IORef [Int] -- ^ sites already charged their compile
  }

newMeter :: SessionCost -> Int64 -> Int64 -> Int64 -> Zone -> Environment -> M.Map String String -> IO Meter
newMeter sc limit memLimit scalarLimit zone env vars =
  Meter limit
    <$> newIORef 0
    <*> newIORef 0
    <*> newIORef 0
    <*> pure sc
    <*> pure memLimit
    <*> newIORef 0
    <*> pure (if scalarLimit <= 0 then memoryLimitsDefault else scalarLimit)
    <*> newIORef 0
    <*> pure zone
    <*> pure env
    <*> newIORef Nothing
    <*> newIORef 0
    <*> pure vars
    <*> newIORef []
  where
    memoryLimitsDefault = limitsDefaultScalarBytes

satAdd :: Int64 -> Int64 -> Int64
satAdd a b = if a > maxBound - b then maxBound else a + b

satMul :: Int64 -> Int64 -> Int64
satMul a b = if b /= 0 && a > maxBound `div` b then maxBound else a * b

throwSql :: SqlError -> IO a
throwSql = throwIO

charge :: Meter -> Int64 -> IO ()
charge m units = do
  u <- readIORef (mUnmetered m)
  when (u == 0 && units > 0) $ do
    hit <- readIORef (mCeilingHit m)
    acc <- readIORef (mAccrued m)
    life <- readIORef (scLifetime (mSession m))
    lifeMax <- readIORef (scLifetimeMax (mSession m))
    when (hit == 0) $ do
      let stmtRemaining = if mLimit m > 0 then mLimit m - acc else maxBound
          lifeRemaining = if lifeMax > 0 then lifeMax - life else maxBound
          stmt = mLimit m > 0 && units >= stmtRemaining
          lifetime = lifeMax > 0 && units >= lifeRemaining
      when stmt (writeIORef (mCeilingHit m) 1)
      when (lifetime && (not stmt || lifeRemaining < stmtRemaining)) (writeIORef (mCeilingHit m) 2)
    writeIORef (mAccrued m) $! satAdd acc units
    writeIORef (scLifetime (mSession m)) $! satAdd life units

guard :: Meter -> IO ()
guard m = do
  hit <- readIORef (mCeilingHit m)
  acc <- readIORef (mAccrued m)
  when (hit == 1 || (mLimit m > 0 && acc >= mLimit m)) $ throwSql (sqlError "54P01" "statement cost limit reached")
  life <- readIORef (scLifetime (mSession m))
  lifeMax <- readIORef (scLifetimeMax (mSession m))
  when (hit == 2 || (lifeMax > 0 && life >= lifeMax)) $ throwSql (sqlError "54P02" "session lifetime cost limit reached")

chargeN :: Meter -> Int64 -> IO ()
chargeN m units = charge m units >> guard m

-- | One interior expression node (cost.md §3 operator_eval).
operation :: Meter -> IO ()
operation m = chargeN m costOperatorEval

unmetered :: Meter -> IO a -> IO a
unmetered m act = do
  modifyIORef' (mUnmetered m) (+ 1)
  act `finally` modifyIORef' (mUnmetered m) (subtract 1)

scalarInput :: Meter -> Int64 -> IO ()
scalarInput m bytes = chargeN m (satMul bytes costScalarByte)

scalarOutput :: Meter -> Int64 -> IO ()
scalarOutput m bytes = scalarInput m bytes >> scalarReserve m bytes

scalarReserve :: Meter -> Int64 -> IO ()
scalarReserve m bytes = do
  used <- readIORef (mScalarUsed m)
  when (bytes > mScalarLimit m - used) $ throwSql (sqlError "54P04" "scalar memory limit reached")
  writeIORef (mScalarUsed m) (used + bytes)

memTryReserve :: Meter -> Int64 -> IO Bool
memTryReserve m bytes = do
  used <- readIORef (mMemUsed m)
  if bytes > maxBound - used || (mMemLimit m /= 0 && bytes > mMemLimit m - used)
    then guard m >> pure False
    else writeIORef (mMemUsed m) (used + bytes) >> pure True

memReserve :: Meter -> Int64 -> IO ()
memReserve m bytes = do
  ok <- memTryReserve m bytes
  when (not ok) $ throwSql (sqlError "54P05" "query memory limit exceeded")

memRelease :: Meter -> Int64 -> IO ()
memRelease m bytes = modifyIORef' (mMemUsed m) (\u -> max 0 (u - bytes))

meterCost :: Meter -> IO Int64
meterCost m = readIORef (mAccrued m)

statementTime :: Meter -> IO Int64
statementTime m = do
  t <- readIORef (mStatementTime m)
  case t of
    Just v -> pure v
    Nothing -> do
      v <- envClock (mEnv m)
      writeIORef (mStatementTime m) (Just v)
      pure v
