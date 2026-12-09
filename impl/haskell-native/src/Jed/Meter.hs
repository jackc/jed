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
  , metered
  , scalarInput
  , scalarOutput
  , scalarReserve
  , memReserve
  , memActive
  , MeterMark
  , meterMark
  , meterRewind
  , hasCeiling
  , openPending
  , syncPending
  , pendingFits
  , admitBytes
  , releaseBytes
  , memRelease
  , memTryReserve
  , meterCost
  , statementTime
  , stmtClock
  , noteClockRead
  , throwSql
  , satAdd
  , paramTypingError
  , paramCheck
  , paramIndexCheck
  , markFreeParam
  , recordParamWidth
  , satMul
  , Probe
  , newProbe
  , setStage
  , getStage
  , profiling
  , staged
  , atStage
  , withFrozen
  , profiledMeter
  , firstRun
  , traceBinding
  , withBindTrace
  ) where

import Control.Exception (finally, throwIO)
import Control.Monad (when)
import Data.IORef
import Data.Int (Int64)
import qualified Data.Map.Strict as M
import Jed.Env
import Jed.Types (SqlType)
import Jed.Error
import Jed.Gen.Costs
import Jed.Zone
import System.Environment (lookupEnv)
import System.IO (hPutStrLn, stderr)
import System.IO.Unsafe (unsafePerformIO)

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
  , mStatementTime :: IORef (Maybe Int64) -- ^ the transaction clock (entropy.md §1), shared by a block's statements
  , mStmtClock :: IORef (Maybe Int64) -- ^ the statement clock (uuidv7)
  , mUuidCounter :: IORef Int
  , mVariables :: M.Map String String
  , mRegexCompiles :: IORef [Int] -- ^ sites already charged their compile
  , mParamUse :: IORef (M.Map Int (Int, Int)) -- ^ per $N: (uses, context-free uses) (api.md §5)
  , mStage :: IORef (Maybe Probe) -- ^ EXPLAIN ANALYZE: the plan node charges are attributed to (explain.md §3)
  , mAffected :: IORef Int64 -- ^ rows a DML statement affected
  , mFrozen :: IORef Int -- ^ > 0: stage switches are ignored (a plan's repeated execution, explain.md §3)
  , mBindTrace :: IORef (Maybe [String]) -- ^ view re-validation: every column binding resolved (views.md §8)
  , mParamWidth :: IORef (M.Map Int (Int, Int)) -- ^ per integer $N: (widest context bits, bits its value needs) (api.md §5)
  , mRefDepths :: IORef (M.Map String Int) -- ^ the statement text's deepest reference to each relation (views.md §4.1)
  , mPendingHeld :: IORef Int64 -- ^ the transaction's pending write bytes the account holds (memory.md §7.3)
  , mParamFixed :: IORef (M.Map Int (Int, SqlType)) -- ^ per $N: the clause rank and type of its first typed occurrence (functions.md §9.1)
  , mParamClause :: IORef (Maybe Int) -- ^ the SELECT clause resolving: FROM 0, GROUP BY 1, select list 2, HAVING 3, WHERE 4, ORDER BY 5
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
    <*> newIORef Nothing
    <*> newIORef 0
    <*> pure vars
    <*> newIORef []
    <*> newIORef M.empty
    <*> newIORef Nothing
    <*> newIORef 0
    <*> newIORef 0
    <*> newIORef Nothing
    <*> newIORef M.empty
    <*> newIORef M.empty
    <*> newIORef 0
    <*> newIORef M.empty
    <*> newIORef Nothing
  where
    memoryLimitsDefault = limitsDefaultScalarBytes

-- | Parameter typing (api.md §5). Partial (at an evaluation): a parameter whose every use so far
-- is context-free is 42P18. Full (the statement's end, or a missing value's evaluation): also a
-- gap in $1..$N, then a supplied-value count that differs from N is 42601.
paramTypingError :: Meter -> IO ()
paramTypingError m = paramCheck m False 0

-- | One parameter's evaluation-time check: every use so far context-free is 42P18 (O(log n)).
paramIndexCheck :: Meter -> Int -> IO ()
paramIndexCheck m i = do
  use <- readIORef (mParamUse m)
  case M.lookup i use of
    Just (u, f) | u <= f -> throwIO (sqlError "42P18" ("could not determine data type of parameter $" ++ show i))
    _ -> pure ()

paramCheck :: Meter -> Bool -> Int -> IO ()
paramCheck m full nargs = do
  use <- readIORef (mParamUse m)
  let mx = maybe 0 fst (M.lookupMax use)
      untyped i = maybe full (\(u, f) -> u <= f) (M.lookup i use)
  case [i | i <- [1 .. mx], untyped i] of
    (i : _) -> throwIO (sqlError "42P18" ("could not determine data type of parameter $" ++ show i))
    [] -> do
      when (full && nargs /= mx) $ throwIO (sqlError "42601" ("bind message supplies " ++ show nargs ++ " parameters, but the statement requires " ++ show mx))
      -- repeated integer constraints bind at their widest width: the value must fit it (22003)
      when full $ do
        widths <- readIORef (mParamWidth m)
        case [w | (_, (w, need)) <- M.toList widths, need > w] of
          (w : _) -> throwIO (sqlError "22003" ("i" ++ show w ++ " out of range"))
          [] -> pure ()

-- | An integer context of $N (api.md §5): its width, and the width the bound value needs.
recordParamWidth :: Meter -> Int -> Int -> Int -> IO ()
recordParamWidth m i width need = modifyIORef' (mParamWidth m) (M.insertWith (\_ (w, n) -> (max w width, n)) i (width, need))

-- | A use of $N in a position that gives it no type (a bare select item, an IS NULL operand).
markFreeParam :: Meter -> Int -> IO ()
markFreeParam m i = modifyIORef' (mParamUse m) (M.insertWith (\_ (u, f) -> (u, f + 1)) i (0, 1))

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
    st <- readIORef (mStage m)
    case st of
      Just p -> modifyIORef' p (`satAdd` units)
      Nothing -> pure ()

-- | One plan node's exclusive actual cost under EXPLAIN ANALYZE (explain.md §3): every charge made
-- while the node is the current stage. A node's inclusive actual cost is its own plus its children's.
type Probe = IORef Int64

newProbe :: IO Probe
newProbe = newIORef 0

profiling :: Meter -> IO Bool
profiling m = (\case Just _ -> True; Nothing -> False) <$> readIORef (mStage m)

getStage :: Meter -> IO (Maybe Probe)
getStage m = readIORef (mStage m)

-- | Make a node the current stage (only while profiling).
setStage :: Meter -> Maybe Probe -> IO ()
setStage m p = case p of
  Nothing -> pure ()
  Just _ -> do
    cur <- readIORef (mStage m)
    fz <- readIORef (mFrozen m)
    case cur of
      Just _ | fz == 0 -> writeIORef (mStage m) p
      _ -> pure ()

-- | Run an action with a node as the current stage, restoring the caller's afterwards.
atStage :: Meter -> Maybe Probe -> IO a -> IO a
atStage m p act = case p of
  Nothing -> act
  Just _ -> do
    old <- readIORef (mStage m)
    fz <- readIORef (mFrozen m)
    case old of
      Just _ | fz == 0 -> do
        writeIORef (mStage m) p
        r <- act
        writeIORef (mStage m) old
        pure r
      _ -> act

-- | A row source whose own work is charged to a node: the caller's stage is restored around every
-- row handed to the sink (the parent's work) and after the source finishes.
staged :: Maybe Probe -> (Meter -> (a -> IO Bool) -> IO ()) -> Meter -> (a -> IO Bool) -> IO ()
staged p src m sink = case p of
  Nothing -> src m sink
  Just _ -> do
    old <- readIORef (mStage m)
    fz <- readIORef (mFrozen m)
    case old of
      Just _ | fz == 0 -> do
        writeIORef (mStage m) p
        src m (\row -> do
          writeIORef (mStage m) old
          r <- sink row
          writeIORef (mStage m) p
          pure r)
        writeIORef (mStage m) old
      _ -> src m sink

-- | A fresh statement meter with the same limits, session, and settings, profiling from the start
-- (EXPLAIN ANALYZE's inner statement, explain.md §3).
profiledMeter :: Meter -> Probe -> IO Meter
profiledMeter m root = do
  acc <- newIORef 0
  hit <- newIORef 0
  un <- newIORef 0
  mem <- newIORef 0
  sc <- newIORef 0
  rx <- newIORef []
  pu <- newIORef M.empty
  pw <- newIORef M.empty
  stage <- newIORef (Just root)
  aff <- newIORef 0
  fz <- newIORef 0
  pure m {mFrozen = fz, mAccrued = acc, mCeilingHit = hit, mUnmetered = un, mMemUsed = mem, mScalarUsed = sc, mRegexCompiles = rx, mParamUse = pu, mParamWidth = pw, mStage = stage, mAffected = aff}

-- | A plan's executions after its first charge the caller's stage: the rendered nodes keep the
-- first execution's attribution, their parent the rest (Go's first-checkpoint matching).
firstRun :: IORef Bool -> (Meter -> (a -> IO Bool) -> IO ()) -> Meter -> (a -> IO Bool) -> IO ()
firstRun ran src m sink = do
  done <- readIORef ran
  prof <- profiling m
  if not prof
    then src m sink
    else
      if not done
        then writeIORef ran True >> src m sink
        else do
          modifyIORef' (mFrozen m) (+ 1)
          src m (\row -> do
            modifyIORef' (mFrozen m) (subtract 1)
            r <- sink row
            modifyIORef' (mFrozen m) (+ 1)
            pure r) `finally` modifyIORef' (mFrozen m) (subtract 1)

-- | Run with stage switches ignored: every charge lands on the current stage.
withFrozen :: Meter -> IO a -> IO a
withFrozen m act = do
  modifyIORef' (mFrozen m) (+ 1)
  act `finally` modifyIORef' (mFrozen m) (subtract 1)

-- | Record one name binding while a view is re-planned for re-validation.
traceBinding :: Meter -> String -> IO ()
traceBinding m s = modifyIORef' (mBindTrace m) (fmap (s :))

-- | Run a planning action recording its name bindings in order.
withBindTrace :: Meter -> IO a -> IO (a, [String])
withBindTrace m act = do
  old <- readIORef (mBindTrace m)
  writeIORef (mBindTrace m) (Just [])
  r <- act `finally` pure ()
  t <- readIORef (mBindTrace m)
  writeIORef (mBindTrace m) old
  pure (r, maybe [] reverse t)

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

-- | Run with charges counted even inside an 'unmetered' region: an uncorrelated subquery that
-- unmetered work (an ordered-set or hypothetical-set direct argument at finalize) runs on first use
-- still charges the statement (cost.md "Subqueries").
metered :: Meter -> IO a -> IO a
metered m act = do
  saved <- readIORef (mUnmetered m)
  writeIORef (mUnmetered m) 0
  act `finally` writeIORef (mUnmetered m) saved

scalarInput :: Meter -> Int64 -> IO ()
scalarInput m bytes = chargeN m (satMul bytes costScalarByte)

scalarOutput :: Meter -> Int64 -> IO ()
scalarOutput m bytes = scalarInput m bytes >> scalarReserve m bytes

scalarReserve :: Meter -> Int64 -> IO ()
scalarReserve m bytes = do
  used <- readIORef (mScalarUsed m)
  when (bytes > mScalarLimit m - used) $ throwSql (sqlError "54P04" "scalar memory limit reached")
  writeIORef (mScalarUsed m) (used + bytes)

-- | Whether the statement has a finite query-memory budget (memory.md §2): with none, no size is
-- ever computed.
memActive :: Meter -> Bool
memActive m = mMemLimit m > 0

{-# NOINLINE traceMemOn #-}
traceMemOn :: Bool
traceMemOn = unsafePerformIO (maybe False (const True) <$> lookupEnv "JED_TRACE_MEM")

-- | Reserve live query memory: 54P05 when it would pass the limit, after the cost guard (cost wins).
admitBytes :: Meter -> String -> Int64 -> IO ()
admitBytes m label bytes = when (memActive m) $ do
  used <- readIORef (mMemUsed m)
  when traceMemOn $ hPutStrLn stderr ("MEM + " ++ show bytes ++ " -> " ++ show (used + bytes) ++ "  " ++ label)
  if bytes > mMemLimit m - used
    then guard m >> throwSql (sqlError "54P05" ("query memory exceeded the limit of " ++ show (mMemLimit m) ++ " bytes"))
    else writeIORef (mMemUsed m) (used + bytes)

-- | Return live query memory; never errors, never below zero.
releaseBytes :: Meter -> String -> Int64 -> IO ()
releaseBytes m label bytes = when (memActive m) $ do
  used <- readIORef (mMemUsed m)
  when traceMemOn $ hPutStrLn stderr ("MEM - " ++ show bytes ++ " -> " ++ show (max 0 (used - bytes)) ++ "  " ++ label)
  writeIORef (mMemUsed m) (max 0 (used - bytes))

-- | What a discarded lane attempt restores (cost.md §6.1 step 1): accrued cost, the ceiling mark,
-- the session cumulative total, the scalar allowance, and the query-memory balance.
data MeterMark = MeterMark !Int64 !Int !Int64 !Int64 !Int64

meterMark :: Meter -> IO MeterMark
meterMark m =
  MeterMark <$> readIORef (mAccrued m) <*> readIORef (mCeilingHit m) <*> readIORef (scLifetime (mSession m))
    <*> readIORef (mScalarUsed m) <*> readIORef (mMemUsed m)

meterRewind :: Meter -> MeterMark -> IO ()
meterRewind m (MeterMark a h l s q) = do
  writeIORef (mAccrued m) a
  writeIORef (mCeilingHit m) h
  writeIORef (scLifetime (mSession m)) l
  writeIORef (mScalarUsed m) s
  when traceMemOn $ hPutStrLn stderr ("MEM = " ++ show q ++ "  attempt rewind")
  writeIORef (mMemUsed m) q

-- | The statement's account opens holding the transaction's pending bytes (memory.md §7.3).
openPending :: Meter -> Int64 -> IO ()
openPending m pending = when (memActive m) $ do
  modifyIORef' (mMemUsed m) (+ pending)
  writeIORef (mPendingHeld m) pending
  when traceMemOn $ hPutStrLn stderr ("MEM + " ++ show pending ++ " -> " ++ show pending ++ "  pending (open)")

-- | After a write phase: bring the held pending bytes to the transaction's current ones — growth is
-- reserved (54P05, cost first), a shrink returned.
syncPending :: Meter -> Int64 -> IO ()
syncPending m pending = when (memActive m) $ do
  held <- readIORef (mPendingHeld m)
  if pending > held then admitBytes m "pending writes" (pending - held) else releaseBytes m "pending writes" (held - pending)
  writeIORef (mPendingHeld m) pending

-- | After a successful statement: the pending bytes alone must fit the budget (cost first).
pendingFits :: Meter -> Int64 -> IO ()
pendingFits m pending = when (memActive m && pending > mMemLimit m) $ do
  guard m
  throwSql (sqlError "54P05" ("query memory exceeded the limit of " ++ show (mMemLimit m) ++ " bytes"))

-- | A statement cost ceiling or a session lifetime budget is armed.
hasCeiling :: Meter -> IO Bool
hasCeiling m = do
  lifeMax <- readIORef (scLifetimeMax (mSession m))
  pure (mLimit m > 0 || lifeMax > 0)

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
    Nothing -> stmtClock m

-- | The statement clock: read once per statement; the first clock read of a transaction also
-- resolves its transaction clock (entropy.md §1).
stmtClock :: Meter -> IO Int64
stmtClock m = do
  t <- readIORef (mStmtClock m)
  case t of
    Just v -> pure v
    Nothing -> do
      v <- envClock (mEnv m)
      writeIORef (mStmtClock m) (Just v)
      noteClockRead m v
      pure v

-- | Any clock read resolves an unresolved transaction clock.
noteClockRead :: Meter -> Int64 -> IO ()
noteClockRead m v = modifyIORef' (mStatementTime m) (maybe (Just v) Just)
