{-# LANGUAGE ScopedTypeVariables #-}
module Main (main) where

import CorpusFile
import Conformance
import Jed.Engine
import Jed.Env
import Jed.Render
import Jed.Zone
import Jed.Types
import Control.Exception (try)
import Control.Monad (forM, forM_)
import Data.List (isPrefixOf)
import Jed.Error
import Jed.Parser
import System.Environment (getArgs)
import System.Exit (exitFailure)
import System.IO

main :: IO ()
main = do
  hSetEncoding stdout utf8
  args <- getArgs
  case args of
    ("parse-corpus" : files) -> parseCorpus files
    ("conformance" : "-v" : files) -> runFiles True files >>= \ok -> if ok then pure () else exitFailure
    ("conformance" : files) -> runFiles False files >>= \ok -> if ok then pure () else exitFailure
    ("query" : sqls@(_ : _)) -> do
      -- each statement runs in turn in one session; every result is printed
      db <- newMemoryDatabase emptyEnvironment
      h <- newSession db
      forM_ sqls $ \sql -> do
        r <- try (runSql h sql [])
        case r of
          Left (e :: SqlError) -> putStrLn ("ERROR " ++ errCode e ++ ": " ++ errMessage e ++ " (cost " ++ show (errCost e) ++ ")")
          Right res -> do
            putStrLn ("names: " ++ show (qrNames res))
            putStrLn ("types: " ++ show (map resultTypeName (qrTypes res)))
            mapM_ (putStrLn . unwords . map (renderValue utcZone)) (qrRows res)
            putStrLn ("cost: " ++ show (qrCost res))
    ("parse" : sql : _) -> print (parseStatement sql)
    _ -> hPutStrLn stderr "usage: jed-hs parse-corpus FILES | parse SQL" >> exitFailure

parseCorpus :: [FilePath] -> IO ()
parseCorpus files = do
  results <- forM files $ \f -> do
    h <- openFile f ReadMode
    hSetEncoding h utf8
    content <- hGetContents h
    case readCorpus content of
      Left e -> putStrLn ("READ " ++ f ++ ": " ++ e) >> pure (0 :: Int, 1 :: Int)
      Right recs -> do
        bad <- forM recs $ \r -> do
          let expect42601 = "statement error 42601" `isPrefixOf` recHeader r || "statement error 54001" `isPrefixOf` recHeader r
                || "statement error 42622" `isPrefixOf` recHeader r || "statement error 0A000" `isPrefixOf` recHeader r
                || "statement error 22003" `isPrefixOf` recHeader r || "statement error 22023" `isPrefixOf` recHeader r
          case parseStatement (recSql r) of
            Left e | not expect42601 -> do
              putStrLn (f ++ ":" ++ show (recLine r) ++ ": " ++ show e ++ "\n   " ++ take 200 (recSql r))
              pure 1
            _ -> pure 0
        pure (length recs, sum bad)
  let total = sum (map fst results)
      bad = sum (map snd results)
  putStrLn ("records: " ++ show total ++ ", unexpected parse failures: " ++ show bad)
  forM_ [] (\() -> pure ())
  let _ = errCode
  pure ()
