-- | The shared corpus harness contract (spec/design/conformance.md): one fresh database per file,
-- record directives applied per record, rows compared by sort mode, costs and metadata checked.
module Conformance (runFiles) where

import Control.Exception (SomeException, catch, evaluate, throwIO, try)
import Control.Monad (forM, forM_, unless, when)
import CorpusFile
import Data.Char (isSpace, toLower)
import Data.IORef
import Data.List (intercalate, isPrefixOf, sort)
import qualified Data.Map.Strict as M
import Data.Maybe (fromMaybe, isJust)
import Jed.Engine
import Jed.Env
import Jed.Host (emptyRegistry)
import Jed.HostExt.Inet (inetRegistry)
import Jed.HostExt.Layouts (layoutsRegistry)
import Jed.Error
import Jed.Render
import Jed.Session
import Jed.Types
import Jed.Value
import Jed.Zone
import Jed.Uca
import Jed.ImageLoad (openImage)
import System.IO.Unsafe (unsafePerformIO)
import Jed.Meter (SessionCost (..))
import qualified Data.ByteString as B
import Data.Bits (shiftR, xor)
import Data.Word (Word64)
import System.IO hiding (Handle)
import System.Timeout (timeout)
import Text.Read (readMaybe)

data FileResult = FileResult {frPassed :: Int, frTotal :: Int, frOk :: Bool, frInapplicable :: Bool}

runFiles :: Bool -> [FilePath] -> IO Bool
runFiles verbose files = do
  results <- forM files $ \f -> do
    r <- timeout 120000000 (runFile verbose f `catch` \(e :: SomeException) -> do
      putStrLn ("FAIL " ++ f ++ ": harness error: " ++ take 300 (show e))
      pure (FileResult 0 1 False False))
    case r of
      Just x -> pure x
      Nothing -> do
        putStrLn ("FAIL " ++ f ++ ": timeout")
        pure (FileResult 0 1 False False)
  let applicable = filter (not . frInapplicable) results
      passedFiles = length (filter frOk applicable)
      recs = sum (map frPassed applicable)
      total = sum (map frTotal applicable)
  putStrLn ("files: " ++ show passedFiles ++ "/" ++ show (length applicable) ++ " passed (" ++ show (length results - length applicable) ++ " inapplicable); records: " ++ show recs ++ "/" ++ show total)
  pure (passedFiles == length applicable)

readUtf8 :: FilePath -> IO String
readUtf8 f = do
  h <- openFile f ReadMode
  hSetEncoding h utf8
  s <- hGetContents h
  _ <- evaluate (length s)
  hClose h
  pure s

trim :: String -> String
trim = f . f where f = reverse . dropWhile isSpace

runFile :: Bool -> FilePath -> IO FileResult
runFile verbose file = do
  content <- readUtf8 file
  let fds = fileDirectives content
      skipMemory = any (\(k, v) -> k == "skip" && ("memory" `isPrefixOf` v)) fds
      concurrency = any (\(k, v) -> k == "format" && trim v == "concurrency") fds
  if skipMemory || concurrency
    then do
      when verbose $ putStrLn ("INAPPLICABLE " ++ file)
      pure (FileResult 0 0 True True)
    else case readCorpus content of
      Left e -> do
        putStrLn ("FAIL " ++ file ++ ": " ++ e)
        pure (FileResult 0 1 False False)
      Right recs -> do
        do
            env0 <- buildEnvironment file fds
            -- a `# fixture:` image runs with jed's production bundle loaded (conformance.md §1)
            let fixture = [words (trim v) | (k, v) <- fds, k == "fixture"]
            env <-
              if null fixture || any ((== "unicode") . fst) (envCollations env0)
                then pure env0
                else do
                  root <- specRootOf file
                  table <- compiledFor root ["collation/17.0.0/root.allkeys"]
                  pure env0 {envCollations = ("unicode", ucaCollation "unicode" table) : envCollations env0}
            opened <- case fixture of
              ((path : rest) : _) -> do
                root <- specRootOf file
                bytes <- B.readFile (root ++ "/spec/" ++ path)
                r <- try (openImage env bytes) :: IO (Either SqlError Database)
                pure (Just (r, case rest of ["error", code] -> Just code; _ -> Nothing))
              _ -> pure Nothing
            case opened of
              Just (Left e, Just code) | errCode e == code -> do
                putStrLn ("PASS " ++ file ++ ": open failed with " ++ code)
                pure (FileResult (length recs) (length recs) True False)
              Just (Left e, _) -> do
                putStrLn ("FAIL " ++ file ++ ": fixture open: " ++ show e)
                pure (FileResult 0 (max 1 (length recs)) False False)
              Just (Right _, Just code) -> do
                putStrLn ("FAIL " ++ file ++ ": fixture opened, expected " ++ code)
                pure (FileResult 0 (max 1 (length recs)) False False)
              _ -> runOn file verbose fds env (case opened of Just (Right d, _) -> Just d; _ -> Nothing) recs

runOn :: FilePath -> Bool -> [(String, String)] -> Environment -> Maybe Database -> [Record] -> IO FileResult
runOn file verbose fds env mdb recs = do
            db <- maybe (newMemoryDatabase env) pure mdb
            -- `# attach: name` attaches a fresh, empty read-write in-memory database (attached-databases.md §4)
            forM_ [trim v | (k, v) <- fds, k == "attach"] (attachMemory db)
            h <- newSession db
            clockRef <- newIORef Nothing
            failures <- newIORef (0 :: Int)
            passed <- newIORef (0 :: Int)
            forM_ recs $ \r -> do
              res <- try (runRecord h r) :: IO (Either SomeException ())
              case res of
                Right () -> modifyIORef' passed (+ 1)
                Left e -> do
                  n <- readIORef failures
                  when (n == 0 || verbose) $ putStrLn ("FAIL " ++ file ++ ":" ++ show (recLine r) ++ ": " ++ take 160 (oneLine (recSql r)) ++ "\n    " ++ take 400 (show e))
                  writeIORef failures (n + 1)
            let _ = clockRef
            n <- readIORef failures
            p <- readIORef passed
            when (n == 0) $ putStrLn ("PASS " ++ file ++ ": " ++ show (length recs) ++ " records")
            pure (FileResult p (length recs) (n == 0) False)
  where
    oneLine = map (\c -> if c == '\n' then ' ' else c)

-- | The file's environment: a `# load-timezone:` file carries jed's pinned JTZ bundle
-- (spec/tz/fixtures/tzdata.jtz, timezones.md §11), found by walking up to the spec/ root.
buildEnvironment :: FilePath -> [(String, String)] -> IO Environment
buildEnvironment file fds = do
  root <- specRoot file
  tzs <-
    if any ((== "load-timezone") . fst) fds
      then do
        bytes <- B.readFile (root ++ "/spec/tz/fixtures/tzdata.jtz")
        tz <- either throwIO pure (loadTzData bytes)
        pure [tz]
      else pure []
  -- `# load-collation: name = def[, def…]`: compile the definition files (spec-relative), joined by
  -- newlines, into the named collation (spec/collation/README.md §1)
  colls <- forM [v | (k, v) <- fds, k == "load-collation"] $ \v -> do
    let (name, rest) = break (== '=') v
        files = map trim (splitComma (drop 1 rest))
    table <- compiledFor root files
    pure (trim name, ucaCollation (trim name) table)
  -- `# load-extension: inet` registers the example host extension (conformance.md §1)
  let exts = [trim v | (k, v) <- fds, k == "load-extension"]
      host
        | "inet" `elem` exts = inetRegistry
        | "layouts" `elem` exts = layoutsRegistry
        | otherwise = emptyRegistry
  pure emptyEnvironment {envTimeZones = tzs, envCollations = colls, envHost = host}
  where
    splitComma t = case break (== ',') t of
      (a, _ : more) -> a : splitComma more
      (a, []) -> [a]
    specRoot f = pure (go "" f)
    go acc rest
      | "spec/conformance/" `isPrefixOf` rest = if null acc then "." else reverse (drop 1 acc)
      | otherwise = case rest of
          [] -> "."
          (c : cs) -> go (c : acc) cs

specRootOf :: FilePath -> IO FilePath
specRootOf f = pure (go "" f)
  where
    go acc rest
      | "spec/conformance/" `isPrefixOf` rest = if null acc then "." else reverse (drop 1 acc)
      | otherwise = case rest of
          [] -> "."
          (c : cs) -> go (c : acc) cs

-- | Compiled collation tables, by definition file list (the root is ~40k lines: compile once).
{-# NOINLINE collationCache #-}
collationCache :: IORef (M.Map [String] UcaTable)
collationCache = unsafePerformIO (newIORef M.empty)

compiledFor :: FilePath -> [String] -> IO UcaTable
compiledFor root files = do
  cache <- readIORef collationCache
  case M.lookup files cache of
    Just t -> pure t
    Nothing -> do
      defs <- mapM (\f -> readUtf8 (root ++ "/spec/" ++ f)) files
      t <- either throwIO pure (compileCollation (intercalate "\n" defs))
      modifyIORef' collationCache (M.insert files t)
      pure t

failH :: String -> IO a
failH = ioError . userError

runRecord :: Handle -> Record -> IO ()
runRecord h r = do
  -- `# upgrade-collations:` runs the COLLATION UPGRADE migration when it is read (conformance.md §1)
  when (M.member "upgrade-collations" (recDirectives r)) $ upgradeCollations (hDb h)
  let ds = recDirectives r
      get k = M.lookup k ds
      num k d = fromMaybe d (get k >>= readMaybe . trim)
      sref = sesSettings (hSession h)
  zone <- case get "timezone" of
    Nothing -> pure utcZone
    Just name -> do
      env <- readIORef (dbEnv (hDb h))
      either throwIO pure (envZone env (trim name) False)
  modifyIORef' sref $ \s ->
    s
      { stMaxCost = num "max_cost" 0
      , stMaxScalarBytes = num "max_scalar_bytes" 0
      , stMaxQueryMemory = num "max_query_memory_bytes" 0
      , stMaxTempStorage = num "max_temp_storage_bytes" 0
      , stWorkMem = num "work_mem" 268435456
      , stMaxSqlLength = num "max_sql_length" 1048576
      , stZone = zone
      , stZoneName = maybe "UTC" trim (get "timezone")
      , stAllowDdl = get "allow_ddl" /= Just "off"
      , stAllowTempDdl = fmap (\v -> trim v /= "off") (get "allow_temp_ddl")
      , stDefaultPrivileges = maybe ["select", "insert", "update", "delete"] privList (get "default_privileges")
      , stGrants = maybe [] grantList (get "grant")
      , stRevokes = maybe [] grantList (get "revoke")
      }
  -- `# lifetime_max_cost:` is sticky: it sets the session budget for the rest of the file
  forM_ (get "lifetime_max_cost" >>= readMaybe . trim) $ \n -> writeIORef (scLifetimeMax (sesCost (hSession h))) n
  let header = words (recHeader r)
      isQuery = take 1 header == ["query"]
      tags = if isQuery && length header >= 2 then header !! 1 else ""
      sortMode = if isQuery && length header >= 3 then header !! 2 else "nosort"
  expectedError <-
    if isQuery
      then pure Nothing
      else case header of
        ["statement", "ok"] -> pure Nothing
        ("statement" : "error" : code : _) -> pure (Just code)
        _ -> failH ("unsupported statement header " ++ recHeader r)
  params <- case get "params" of
    Nothing -> pure []
    Just p | null (trim p) -> pure []
    Just p -> do
      -- an empty host array (`ARRAY[]`) carries no element type: it binds by its context
      let emptyArrays str = case str of
            [] -> []
            ('A' : 'R' : 'R' : 'A' : 'Y' : '[' : ']' : rest) -> "'{}'::text[]" ++ emptyArrays rest
            (c : rest) -> c : emptyArrays rest
      res <- runSql h ("SELECT " ++ emptyArrays p) []
      case qrRows res of
        [row] -> pure row
        _ -> failH "parameter expression did not produce one row"
  -- `# clock: N` fixes the statement clock; `# clock_advance: start,step` advances per read
  env0 <- readIORef (dbEnv (hDb h))
  case (get "clock", get "clock_advance") of
    (Just c, _) | Just n <- readMaybe (trim c) -> writeIORef (dbEnv (hDb h)) env0 {envClock = pure n}
    (_, Just ca) | (a, ',' : b) <- break (== ',') (trim ca), Just start <- readMaybe (trim a), Just step <- readMaybe (trim b) -> do
      ref <- newIORef start
      writeIORef (dbEnv (hDb h)) env0 {envClock = atomicModifyIORef' ref (\v -> (v + step, v))}
    _ -> pure ()
  case get "seed" >>= readMaybe . trim of
    Just seed -> do
      env1 <- readIORef (dbEnv (hDb h))
      st <- newIORef (fromInteger (seed `mod` (2 ^ (64 :: Int))) :: Word64)
      writeIORef (dbEnv (hDb h)) env1 {envRandom = splitmixFill st}
    Nothing -> pure ()
  -- `# max_storage_bytes: N [database]` sets a database's limit on the handle from here on
  -- (memory.md §8.1); one line per database
  forM_ (maybe [] lines (get "max_storage_bytes")) $ \line -> case words line of
    [n] | Just v <- readMaybe n -> setMaxStorageBytes (hDb h) "main" v
    [n, db] | Just v <- readMaybe n -> setMaxStorageBytes (hDb h) db v
    _ -> failH ("bad max_storage_bytes directive: " ++ line)
  -- `# set: name=value, …` configures session variables for this record (names fold to lowercase)
  vars0 <- stVariables <$> readIORef sref
  case get "set" of
    Just spec -> do
      let pairs = [(map toLowerC (trim k), trim (drop 1 v)) | item <- splitComma spec, let (k, v) = break (== '=') item, not (null (trim k))]
      modifyIORef' sref (\s -> s {stVariables = M.union (M.fromList pairs) (stVariables s)})
    Nothing -> pure ()
  outcome0 <- try (runSql h (recSql r) params) :: IO (Either SqlError QueryResult)
  modifyIORef' sref (\s -> s {stVariables = vars0})
  writeIORef (dbEnv (hDb h)) env0
  let outcome = outcome0
  case (expectedError, outcome) of
    (Just code, Left e) -> do
      unless (errCode e == code) $ failH ("SQLSTATE: expected " ++ code ++ ", got " ++ errCode e ++ " (" ++ errMessage e ++ ")")
      checkCost (fromIntegral (errCost e))
    (Just code, Right _) -> failH ("SQLSTATE: expected " ++ code ++ ", got success")
    (Nothing, Left e) -> failH ("unexpected SQLSTATE " ++ errCode e ++ ": " ++ errMessage e)
    (Nothing, Right res) -> do
      checkCost (qrCost res)
      when isQuery $ do
        case get "names" of
          Just ns -> let want = map trim (splitComma ns) in unless (want == qrNames res) $ failH ("names: expected " ++ show want ++ ", got " ++ show (qrNames res))
          Nothing -> pure ()
        case get "types" of
          Just ts -> let want = map trim (splitComma ts); got = map resultTypeName (qrTypes res) in unless (want == got) $ failH ("types: expected " ++ show want ++ ", got " ++ show got)
          Nothing -> pure ()
        settings <- readIORef sref
        let cells = concatMap (map (renderValue (stZone settings))) (qrRows res)
            width = max 1 (length tags)
            actual = sortCells sortMode width cells
            expected = sortCells sortMode width (recExpected r)
        unless (length expected == length actual) $ failH ("value count: expected " ++ show (length expected) ++ ", got " ++ show (length actual) ++ "\n    got: " ++ unwords actual)
        forM_ (zip3 [0 :: Int ..] expected actual) $ \(i, e, a) ->
          unless (e == a || (tags !! (i `mod` width) == 'R' && realEqual e a)) $
            failH ("cell " ++ show i ++ ": expected " ++ e ++ ", got " ++ a ++ "\n    got: " ++ unwords actual)
  where
    toLowerC c = if c >= 'A' && c <= 'Z' then toEnum (fromEnum c + 32) else c
    checkCost actual = case M.lookup "cost" (recDirectives r) of
      Just c -> case readMaybe (trim c) :: Maybe Integer of
        Just want -> unless (want == toInteger actual) $ failH ("cost: expected " ++ show want ++ ", got " ++ show actual)
        Nothing -> failH "invalid cost directive"
      Nothing -> pure ()

splitComma :: String -> [String]
splitComma s = case break (== ',') s of
  (a, []) -> [a]
  (a, _ : rest) -> a : splitComma rest

sortCells :: String -> Int -> [String] -> [String]
sortCells mode width cells = case mode of
  "nosort" -> cells
  "valuesort" -> sort cells
  _ -> concat (sort (chunks cells))
  where
    chunks [] = []
    chunks xs = take width xs : chunks (drop width xs)

realEqual :: String -> String -> Bool
realEqual a b = case (parseD a, parseD b) of
  (Just x, Just y)
    | isNaN x -> isNaN y
    | x == y -> True
    | isInfinite x || isInfinite y -> False
    | otherwise -> abs (x - y) <= 1e-9 * max 1 (max (abs x) (abs y))
  _ -> False
  where
    parseD s = case map toLower s of
      "nan" -> Just (0 / 0)
      "infinity" -> Just (1 / 0)
      "-infinity" -> Just (-1 / 0)
      t -> readMaybe (fixup t) :: Maybe Double
    fixup t = case t of
      ('-' : '.' : r) -> "-0." ++ r
      ('.' : r) -> "0." ++ r
      _ -> let (m, e) = break (== 'e') t in (if last' m == '.' then m ++ "0" else m) ++ (case e of ('e' : '+' : x) -> 'e' : x; _ -> e)
    last' x = if null x then ' ' else last x

_unused :: (Value, SqlType, Bool, String)
_unused = (vBool True, tBool, isJust (Nothing :: Maybe Int), intercalate "" [])

-- | "SELECT, INSERT" → ["select","insert"]; "NONE" → [].
privList :: String -> [String]
privList v = concat [if p == "all" then ["select", "insert", "update", "delete"] else [p] | p <- map (map toLowerAscii . trim) (splitOn ',' v), not (null p), p /= "none"]

-- | Lines of "PRIVS ON object".
grantList :: String -> [(String, [String])]
grantList v =
  [ (trim obj, privList privs)
  | l <- lines v
  , let ws = words l
  , let (pre, post) = break (== "ON") ws
  , not (null post)
  , let privs = unwords pre
  , let obj = unwords (drop 1 post)
  ]

splitOn :: Char -> String -> [String]
splitOn c s = case break (== c) s of
  (a, []) -> [a]
  (a, _ : r) -> a : splitOn c r

toLowerAscii :: Char -> Char
toLowerAscii ch = if ch >= 'A' && ch <= 'Z' then toEnum (fromEnum ch + 32) else ch

-- | The provided deterministic source (entropy.md §2): splitmix64, filled in 8-byte big-endian
-- chunks, a final partial chunk taking the high bytes of one more draw.
splitmixFill :: IORef Word64 -> Int -> IO B.ByteString
splitmixFill ref n = B.pack . take n . concat <$> mapM (const draw) [1 .. (n + 7) `div` 8]
  where
    draw = do
      s0 <- readIORef ref
      let s1 = s0 + 0x9E3779B97F4A7C15
          x1 = (s1 `xor` (s1 `shiftR` 30)) * 0xBF58476D1CE4E5B9
          x2 = (x1 `xor` (x1 `shiftR` 27)) * 0x94D049BB133111EB
          x3 = x2 `xor` (x2 `shiftR` 31)
      writeIORef ref s1
      pure [fromIntegral (x3 `shiftR` (8 * k)) | k <- [7, 6 .. 0 :: Int]]
