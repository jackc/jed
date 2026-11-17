-- | Reader for the shared sqllogictest-style corpus (spec/design/conformance.md §1).
module CorpusFile
  ( Record (..)
  , readCorpus
  , fileDirectives
  ) where

import Data.Char (isSpace)
import Data.List (isPrefixOf)
import qualified Data.Map.Strict as M

data Record = Record
  { recLine :: Int
  , recHeader :: String
  , recSql :: String
  , recExpected :: [String]
  , recDirectives :: M.Map String String
  }
  deriving (Show)

trim :: String -> String
trim = f . f where f = reverse . dropWhile isSpace

directive :: String -> Maybe (String, String)
directive line = case trim line of
  ('#' : rest) ->
    let r = dropWhile isSpace rest
        (k, v) = span (\c -> c `elem` ['a' .. 'z'] || c == '_' || c == '-') r
     in case v of
          (':' : val) | not (null k) -> Just (k, trim val)
          _ -> Nothing
  _ -> Nothing

-- | Directives that bind to the next record.
recordKeys :: [String]
recordKeys =
  [ "cost", "types", "names", "max_cost", "lifetime_max_cost", "params", "timezone", "max_scalar_bytes"
  , "max_query_memory_bytes", "max_sql_length", "max_storage_bytes", "max_temp_storage_bytes", "default_privileges"
  , "grant", "revoke", "allow_ddl", "allow_temp_ddl", "work_mem", "set", "seed", "clock", "clock_advance", "upgrade-collations"
  ]

multiKeys :: [String]
multiKeys = ["grant", "revoke", "set", "max_storage_bytes"]

readCorpus :: String -> Either String [Record]
readCorpus content = go (zip [1 ..] (lines content)) M.empty []
  where
    go [] pending acc
      | not (M.null pending) = Left "dangling harness directives"
      | otherwise = Right (reverse acc)
    go ((n, l) : rest) pending acc
      | all isSpace l = go rest pending acc
      | "#" `isPrefixOf` trim l = case directive l of
          Just (k, v) | k `elem` recordKeys ->
            if k `elem` multiKeys
              then go rest (M.insertWith (\new old -> old ++ "\n" ++ new) k v pending) acc
              else go rest (M.insert k v pending) acc
          _ -> go rest pending acc
      | otherwise =
          let header = trim l
              (sqlLines, rest1) = break (\(_, x) -> null x || x == "----") rest
              (expected, rest2) = case rest1 of
                ((_, "----") : r) -> let (e, r') = break (null . snd) r in (map snd e, r')
                _ -> ([], rest1)
              rec' = Record n header (unlinesNoTrail (map snd sqlLines)) expected pending
           in if "query " `isPrefixOf` header || "statement " `isPrefixOf` header
                then go rest2 M.empty (rec' : acc)
                else Left ("unsupported record at line " ++ show n ++ ": " ++ header)
    unlinesNoTrail = foldr1' (\a b -> a ++ "\n" ++ b)
    foldr1' _ [] = ""
    foldr1' f xs = foldr1 f xs

-- | File-level directives in order (requires, skip, load-timezone, fixture, attach, format…).
fileDirectives :: String -> [(String, String)]
fileDirectives content = [d | Just d <- map directive (lines content)]
