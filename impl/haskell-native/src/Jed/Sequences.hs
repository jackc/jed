-- | Sequences (spec/design/sequences.md): statement-local counters over the snapshot's
-- definitions, published with the statement's result only on success, plus the session's
-- currval/lastval history.
module Jed.Sequences
  ( SeqState (..)
  , SeqHistory
  , newSeqState
  , seqLookup
  , seqInstall
  , seqDiscard
  , applySequences
  , sequenceCall
  , sequenceDefinition
  , serialType
  , sequenceArgName
  , defaultNextval
  , parseSequenceName
  ) where

import Control.Exception (throwIO)
import Control.Monad (forM, forM_, when)
import Data.Char (isAsciiLower, isAsciiUpper, isDigit, toLower)
import Data.IORef
import Data.Int (Int64)
import qualified Data.Map.Strict as M
import Data.Maybe (fromMaybe, isJust)
import Jed.Ast
import Jed.Catalog
import Jed.Error
import Jed.Expr
import Jed.Gen.Costs
import Jed.Meter
import Jed.Types
import Jed.Value

-- | Session history: the last value nextval/setval produced per sequence, and the last advanced.
type SeqHistory = (M.Map Name Int64, Maybe Name)

data SeqState = SeqState
  { ssChanged :: M.Map Name Sequence
  , ssRemoved :: [Name]
  , ssHistory :: M.Map Name Int64
  , ssLast :: Maybe Name
  , ssReadOnly :: Bool -- ^ inside a READ ONLY transaction: advancing a sequence is 25006
  }

newSeqState :: SeqHistory -> SeqState
newSeqState (h, l) = SeqState M.empty [] h l False

seqLookup :: Snapshot -> SeqState -> Name -> Maybe Sequence
seqLookup snap st n
  | n `elem` ssRemoved st = Nothing
  | otherwise = maybe (M.lookup n (snSequences snap)) Just (M.lookup n (ssChanged st))

seqInstall :: IORef SeqState -> Sequence -> IO ()
seqInstall ref s = modifyIORef' ref (\st -> st {ssChanged = M.insert (seqName s) s (ssChanged st), ssRemoved = filter (/= seqName s) (ssRemoved st)})

seqDiscard :: IORef SeqState -> Name -> IO ()
seqDiscard ref n = modifyIORef' ref (\st -> st {ssChanged = M.delete n (ssChanged st), ssRemoved = n : ssRemoved st})

-- | Publish counter changes onto the statement's resulting snapshot (definitions stay the result's).
applySequences :: SeqState -> Snapshot -> Snapshot
applySequences st snap = foldr apply snap (M.elems (ssChanged st))
  where
    apply s sn = case M.lookup (seqName s) (snSequences sn) of
      Just d -> sn {snSequences = M.insert (seqName s) d {seqLast = seqLast s, seqCalled = seqCalled s} (snSequences sn)}
      Nothing -> sn

-- | Parse a regclass-style sequence name argument: one identifier, case-folded unless quoted.
parseSequenceName :: String -> IO Name
parseSequenceName input = case trim input of
  "\"\"" -> pure ""
  '"' : rest | not (null rest) && last rest == '"' -> unquote (init rest)
  t | not (null t) && all identChar t && not (isDigit (head t)) -> pure (map toLower t)
  _ -> throwIO invalid
  where
    invalid = sqlError "42602" ("invalid name syntax")
    identChar c = isAsciiLower c || isAsciiUpper c || isDigit c || c == '_' || c == '$' || c > '\127'
    trim = reverse . dropWhile (== ' ') . reverse . dropWhile (== ' ')
    unquote s = case s of
      [] -> pure []
      '"' : '"' : r -> ('"' :) <$> unquote r
      '"' : _ -> throwIO invalid
      c : r -> (c :) <$> unquote r

sequenceArgName :: Name -> String
sequenceArgName n =
  let bare = not (null n) && and [isAsciiLower c || c == '_' || (i > 0 && isDigit c) | (i, c) <- zip [0 :: Int ..] n]
   in if bare then n else "\"" ++ concatMap (\c -> if c == '"' then "\"\"" else [c]) n ++ "\""

-- | The stored default for a serial or identity column.
defaultNextval :: Name -> (String, Expr)
defaultNextval n =
  let arg = concatMap (\c -> if c == '\'' then "''" else [c]) (sequenceArgName n)
   in ("nextval ( '" ++ arg ++ "' )", Call (FuncCall "nextval" [Lit LString (sequenceArgName n)] False False [] Nothing False))

serialType :: TypeName -> IO (Maybe SqlType)
serialType tn = do
  let r = case tnName tn of
        n | n `elem` ["serial", "serial4"] -> Just tI32
        n | n `elem` ["bigserial", "serial8"] -> Just tI64
        n | n `elem` ["smallserial", "serial2"] -> Just tI16
        _ -> Nothing
  case r of
    Just _ | tnPrecision tn >= 0 || tnDims tn /= 0 -> throwIO (syntaxError "serial types cannot have modifiers")
    _ -> pure r

-- | A sequence definition from options over an optional previous definition (Java Sequences.definition).
sequenceDefinition :: (TypeName -> IO SqlType) -> Name -> Maybe Sequence -> [SeqOption] -> IO Sequence
sequenceDefinition resolveT name old opts = do
  let opt n = lookup n [(soName o, o) | o <- reverse opts]
      num n fallback = case opt n of
        Just o | Just v <- soValue o -> v
        _ -> fallback
  ty <- case opt "as" >>= soType of
    Just tn -> resolveT tn
    Nothing -> pure (maybe tI64 seqType old)
  when (not (isInteger ty)) $ throwIO invalid
  let bounds t = case tKind t of
        KI16 -> (-32768, 32767)
        KI32 -> (-2147483648, 2147483647)
        _ -> (toInteger (minBound :: Int64), toInteger (maxBound :: Int64))
      (low, high) = bounds ty
      -- AS <type>: a bound that was the old type's limit follows the new type (PostgreSQL)
      (oldLow, oldHigh) = maybe (low, high) (bounds . seqType) old
      retyped = isJust (opt "as") && isJust old
      increment = num "increment" (maybe 1 seqIncrement old)
  when (increment == 0) $ throwIO (sqlError "22023" "INCREMENT must not be zero")
  let minimum' = case opt "minimum" of
        Just _ -> num "minimum" (if increment > 0 then 1 else low)
        Nothing -> maybe (if increment > 0 then 1 else low) (\o -> if retyped && seqMin o == oldLow then low else seqMin o) old
      maximum' = case opt "maximum" of
        Just _ -> num "maximum" (if increment > 0 then high else -1)
        Nothing -> maybe (if increment > 0 then high else -1) (\o -> if retyped && seqMax o == oldHigh then high else seqMax o) old
      start = num "start" (maybe (if increment > 0 then minimum' else maximum') seqStart old)
      cache = num "cache" (maybe 1 seqCache old)
      lastV = case opt "restart" of
        Just _ -> num "restart" start
        Nothing -> maybe start seqLast old
      cyc = num "cycle" (if maybe False seqCycle old then 1 else 0) /= 0
  when (minimum' < low || maximum' > high || minimum' >= maximum' || cache < 1 || start < minimum' || start > maximum' || lastV < minimum' || lastV > maximum') $ throwIO invalid
  pure
    Sequence
      { seqName = name
      , seqIncrement = increment
      , seqMin = minimum'
      , seqMax = maximum'
      , seqStart = start
      , seqCache = cache
      , seqLast = lastV
      , seqCycle = cyc
      , seqCalled = maybe False seqCalled old && maybe True (const False) (opt "restart")
      , seqOwner = old >>= seqOwner
      , seqType = ty
      }
  where
    invalid = sqlError "22023" "invalid sequence bounds, start, restart or cache"

-- | nextval/currval/setval/lastval over the statement-local state.
sequenceCall :: Snapshot -> IORef SeqState -> (Name -> IO ()) -> (Expr -> Maybe SqlType -> IO Expression) -> FuncCall -> IO (Maybe Expression)
sequenceCall snap ref recordSeq resolveArg f
  | fn `notElem` ["nextval", "currval", "setval", "lastval"] = pure Nothing
  | otherwise = do
      let count = length (fArgs f)
          badArity = if fn == "lastval" then count /= 0 else if fn == "setval" then count < 2 || count > 3 else count /= 1
      when (fStar f || fDistinct f || maybe False (const True) (fFilter f) || not (null (fOrder f)) || badArity) $
        throwIO (undefinedFunction ("function " ++ fn ++ " does not exist"))
      args <- forM (zip [0 :: Int ..] (fArgs f)) $ \(i, a) -> do
        let expected = if i == 0 then tText else if i == 1 then tI64 else tBool
        e <- resolveArg a (Just expected)
        let t = exType e
        when (tKind t /= KUnknown && tKind t /= tKind expected && not (i == 1 && isInteger t)) $ throwIO (undefinedFunction ("function " ++ fn ++ " does not exist"))
        pure e
      case fArgs f of
        (Lit LString txt : _) -> do
          n <- parseSequenceName txt
          st <- readIORef ref
          when (maybe True (const False) (seqLookup snap st n)) $ throwIO (undefinedTable ("relation \"" ++ n ++ "\" does not exist"))
          recordSeq n
        _ -> pure ()
      pure . Just $
        mkExpr tI64 $ \m -> do
          operation m
          vals <- mapM (\e -> exRun e m) args
          if any isNull vals
            then pure (nullOf tI64)
            else run m vals
  where
    fn = fName f
    run m vals = do
      st <- readIORef ref
      if fn == "lastval"
        then case ssLast st of
          Nothing -> throwIO (sqlError "55000" "lastval is not yet defined in this session")
          Just l -> case (M.lookup l (ssHistory st), seqLookup snap st l) of
            (Just v, Just _) -> pure (vInt64 v)
            _ -> throwIO (sqlError "55000" "lastval is not yet defined in this session")
        else do
          n <- parseSequenceName (textOf (head vals))
          s <- maybe (throwIO (undefinedTable ("relation \"" ++ n ++ "\" does not exist"))) pure (seqLookup snap st n)
          if fn == "currval"
            then maybe (throwIO (sqlError "55000" ("currval of sequence \"" ++ n ++ "\" is not yet defined in this session"))) (pure . vInt64) (M.lookup n (ssHistory st))
            else do
              when (ssReadOnly st) $ throwIO (sqlError "25006" ("cannot execute " ++ fn ++ "() in a read-only transaction"))
              charge m costSequenceAdvance
              guard m
              (value, called, isNext) <-
                if fn == "setval"
                  then do
                    let v = toInteger (intOf (vals !! 1))
                    when (v < seqMin s || v > seqMax s) $ throwIO (sqlError "22003" ("setval: value " ++ show v ++ " is out of bounds for sequence \"" ++ n ++ "\""))
                    pure (v, length vals < 3 || boolOf (vals !! 2), False)
                  else do
                    v <-
                      if seqCalled s
                        then do
                          let next = seqLast s + seqIncrement s
                              outside = next < seqMin s || next > seqMax s || next > toInteger (maxBound :: Int64) || next < toInteger (minBound :: Int64)
                          if outside
                            then
                              if seqCycle s
                                then pure (if seqIncrement s > 0 then seqMin s else seqMax s)
                                else throwIO (sqlError "2200H" ("nextval: reached maximum value of sequence \"" ++ n ++ "\""))
                            else pure next
                        else pure (seqLast s)
                    pure (v, True, True)
              let s' = s {seqLast = value, seqCalled = called}
              modifyIORef' ref $ \x ->
                x
                  { ssChanged = M.insert n s' (ssChanged x)
                  , ssHistory = if called then M.insert n (fromInteger value) (ssHistory x) else ssHistory x
                  , ssLast = if isNext then Just n else ssLast x
                  }
              pure (vInt64 (fromInteger value))

_unusedSeq :: (Maybe Int -> Int, [Int] -> IO ())
_unusedSeq = (fromMaybe 0, \xs -> forM_ xs (const (pure ())))
