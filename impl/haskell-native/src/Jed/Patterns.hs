-- | Pattern matching (grammar.md §22–§22c, regex.md): LIKE / ILIKE (PostgreSQL's MatchText over
-- code points, the lazy trailing-escape 22025), like_escape, the regex operators ~ ~* !~ !~*, the
-- regexp_* functions, the regex substring, SIMILAR TO and similar_to_escape. A constant pattern
-- compiles once at resolve and charges regex_compile on its first evaluation; a per-row pattern
-- compiles (and charges) per evaluation.
module Jed.Patterns
  ( patternBinary
  , patternCall
  , regexSrf
  , likeMatch
  , compileFor
  , foldText
  , similarEscape
  ) where

import Control.Exception (catch, throwIO)
import Control.Monad (forM, forM_, unless, when)
import Data.Array
import Data.IORef
import qualified Data.IntMap.Strict as IM
import qualified Data.IntSet as IS
import Data.Maybe (fromMaybe, isJust, isNothing)
import Data.Char (toLower)
import Jed.Env (Environment (..))
import Jed.Ast
import Jed.AstUtil
import Jed.Casts (throwR)
import Jed.Error
import Jed.Expr
import Jed.Gen.Costs
import Jed.Meter
import Jed.Payload (payload)
import Jed.Regex
import Jed.Resolve (coerceArg, hostRegistry, resolve, stripBpchar)
import Jed.Host (implicitCastReaches)
import Jed.Types
import Jed.Utf8 (utf8Length)
import Jed.Value

foldText :: String -> String
foldText = map foldAscii

-- LIKE ---------------------------------------------------------------------------------------------

data LikeResult = LTrue | LFalse | LAbort
  deriving (Eq)

likeEscapeErr :: SqlError
likeEscapeErr = sqlError "22025" "LIKE pattern must not end with escape character"

-- | PostgreSQL's MatchText with the default backslash escape.
likeMatch :: String -> String -> IO Bool
likeMatch t p = (== LTrue) <$> matchText t p
  where
    matchText txt pat
      | pat == "%" = pure LTrue
      | otherwise = loop txt pat
    loop txt pat = case (txt, pat) of
      (_ : _, '\\' : rest) -> case rest of
        [] -> throwIO likeEscapeErr
        (c : ps) -> if c /= head txt then pure LFalse else loop (tail txt) ps
      (_ : _, '%' : rest) -> percent txt rest
      (_ : ts, '_' : ps) -> loop ts ps
      (c : ts, q : ps) -> if c /= q then pure LFalse else loop ts ps
      ([], _) -> let rest = dropWhile (== '%') pat in pure (if null rest then LTrue else LAbort)
      (_ : _, []) -> pure LFalse
    percent txt pat0 = do
      -- skip consecutive % and _ (each _ consumes one character)
      let skip tx ps = case ps of
            ('%' : r) -> skip tx r
            ('_' : r) -> case tx of
              [] -> Nothing
              (_ : tr) -> skip tr r
            _ -> Just (tx, ps)
      case skip txt pat0 of
        Nothing -> pure LAbort
        Just (tx, []) -> let _ = tx in pure LTrue
        Just (tx, ps) -> do
          firstpat <- case ps of
            ('\\' : c : _) -> pure c
            ['\\'] -> throwIO likeEscapeErr
            (c : _) -> pure c
            [] -> pure ' '
          let try' [] = pure LAbort
              try' cur@(c : rest) =
                if c == firstpat
                  then do
                    r <- loop cur ps
                    if r /= LFalse then pure r else try' rest
                  else try' rest
          try' tx

-- | like_escape(pattern, escape): rewrite into the default backslash form (string-functions.md §3).
likeEscape :: String -> String -> Either SqlError String
likeEscape pat esc = case esc of
  [] -> Right (concatMap (\c -> if c == '\\' then "\\\\" else [c]) pat)
  [e] -> Right (go e pat)
  _ -> Left (sqlError "22025" "invalid escape string")
  where
    go e s = case s of
      [] -> []
      (c : rest)
        | c == e -> case rest of
            (d : r) -> '\\' : d : go e r
            [] -> "\\"
        | c == '\\' -> '\\' : '\\' : go e rest
        | otherwise -> c : go e rest

-- similar_to_escape (regex.md §8f.1) ----------------------------------------------------------------

similarEscape :: String -> Maybe String -> Either SqlError String
similarEscape pat escArg = do
  esc <- case escArg of
    Nothing -> Right (Just '\\')
    Just [] -> Right Nothing
    Just [e] -> Right (Just e)
    Just _ -> Left (sqlError "22025" "invalid escape string")
  body <- go esc pat False False (0 :: Int) (0 :: Int)
  Right ("^(?:" ++ body ++ ")$")
  where
    go _ [] _ _ _ _ = Right ""
    go esc (c : rest) afterEsc inClass k seps
      | afterEsc && c == '"' && not inClass = do
          when (seps >= 2) $ Left (sqlError "2200C" "SQL regular expression may not contain more than two escape-double-quote separators")
          let sep = if seps == 0 then "){1,1}?(" else "){1,1}(?:"
          (sep ++) <$> go esc rest False inClass k (seps + 1)
      | afterEsc = (['\\', c] ++) <$> go esc rest False inClass (if inClass then 3 else k) seps
      | Just c == esc = go esc rest True inClass k seps
      | inClass =
          let out = if c == '\\' then "\\\\" else [c]
              (closes, k')
                | c == ']' && k > 2 = (True, k)
                | c == '^' = (False, k + 1)
                | otherwise = (False, 3)
           in (out ++) <$> go esc rest False (not closes) k' seps
      | c == '[' = ("[" ++) <$> go esc rest False True 1 seps
      | c == '%' = (".*" ++) <$> go esc rest False False k seps
      | c == '_' = ("." ++) <$> go esc rest False False k seps
      | c == '(' = ("(?:" ++) <$> go esc rest False False k seps
      | c `elem` ("\\.^$" :: String) = (['\\', c] ++) <$> go esc rest False False k seps
      | otherwise = ([c] ++) <$> go esc rest False False k seps

-- Regex compile -------------------------------------------------------------------------------------

-- | Compile under a mode, charging regex_compile × |program|.
compileFor :: Meter -> Mode -> String -> IO Program
compileFor m mode pat = do
  p <- throwR (compileRegex mode pat)
  chargeN m (fromIntegral (pSize p) * costRegexCompile)
  pure p

-- | A pattern slot: precompiled at resolve when constant (charged once on first use), else
-- compiled per evaluation.
data PatSlot = PatSlot {psConst :: Maybe (Program, IORef Bool), psExpr :: Expression}

patSlot :: Mode -> Bool -> (String -> Either SqlError String) -> Expression -> IO PatSlot
patSlot mode ci xform e = case exFolded e of
  Just v | not (isNull v) -> do
    pat <- throwR (xform (textOf v))
    p <- throwR (compileRegex mode (if ci then foldPattern pat else pat))
    flag <- newIORef False
    pure (PatSlot (Just (p, flag)) e)
  _ -> pure (PatSlot Nothing e)

-- Function patterns that failed to compile are retried only when a
-- non-NULL row actually reaches the call (regex.md §5).
functionSlot :: Bool -> Expression -> IO PatSlot
functionSlot ci e = patSlot defaultMode ci Right e `catch` \err ->
  if errCode err == "2201B" then pure (PatSlot Nothing e) else throwIO err

-- | The program for this evaluation (Nothing for a NULL pattern).
slotProgram :: Meter -> Mode -> Bool -> (String -> Either SqlError String) -> PatSlot -> IO (Maybe Program)
slotProgram m mode ci xform ps = case psConst ps of
  Just (p, flag) -> do
    done <- readIORef flag
    unless done $ do
      writeIORef flag True
      chargeN m (fromIntegral (pSize p) * costRegexCompile)
    pure (Just p)
  Nothing -> do
    v <- exRun (psExpr ps) m
    if isNull v
      then pure Nothing
      else do
        pat <- throwR (xform (textOf v))
        Just <$> compileFor m mode (if ci then foldPattern pat else pat)

toArr :: String -> (Array Int Char, Int)
toArr s = (listArray (0, length s - 1) s, length s)

isMatch :: Meter -> Program -> String -> IO Bool
isMatch m p s = do
  let (a, n) = toArr s
  isJust <$> searchFrom m p a n 0 IS.empty

-- Operators ------------------------------------------------------------------------------------------

patternOps :: [String]
patternOps = ["like", "not like", "ilike", "not ilike", "~", "~*", "!~", "!~*", "similar", "not similar"]

-- | Resolve a pattern operator, or Nothing.
patternBinary :: Resolver -> String -> Expr -> Expr -> IO (Maybe Expression)
patternBinary r op a b
  | op `notElem` patternOps = pure Nothing
  | otherwise = do
      -- a bpchar subject matches its padded value (bpchar.md §7, PostgreSQL's bpcharlike)
      x0 <- resolve r a Nothing
      x <- case tKind (exType x0) of
        KBpchar -> pure x0 {exType = tText, exRun = \m -> (\v -> v {vType = tText}) <$> exRun x0 m}
        KText -> pure x0
        _ | implicitCastReaches (hostRegistry r) (exType x0) tText -> coerceArg r x0 tText
        _ -> resolve r a (Just tText)
      -- a SIMILAR pattern of constant text translates (and precompiles) at resolve (regex.md §8f.2)
      y <- case unwrap b of
        Call f | fName f == "similar_to_escape", op `elem` ["similar", "not similar"], all isTextLit (fArgs f) -> do
          let lits = [t | arg <- fArgs f, Lit LString t <- [unwrap arg]]
          translated <- throwR (similarEscape (head lits) (case drop 1 lits of (e : _) -> Just e; [] -> Nothing))
          pure (constExpr (vText translated))
        _ -> do
          y0 <- resolve r b (Just tText)
          if implicitCastReaches (hostRegistry r) (exType y0) tText then coerceArg r y0 tText else pure y0
      unless (tKind (exType x) == KText && tKind (exType y) == KText) $
        throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " " ++ op ++ " " ++ typeName (exType y)))
      let negated = take 4 op == "not " || take 1 op == "!"
          node = (\e -> e {exNode = NCall op [x, y], exConstant = exConstant x && exConstant y})
      if op `elem` ["like", "not like", "ilike", "not ilike"]
        then do
          let ci = op `elem` ["ilike", "not ilike"]
          pure . Just . node . mkExpr tBool $ \m -> do
            operation m
            pv <- exRun y m
            sv <- exRun x m
            if isNull sv || isNull pv
              then pure (nullOf tBool)
              else do
                let s = textOf sv
                    p = textOf pv
                -- with a Unicode bundle loaded (its casing section), ILIKE folds by the simple
                -- lowercase mapping; without one, ASCII only (collation.md §16)
                let fold = if null (envCollations (mEnv m)) then foldText else map toLower
                res <- if ci then likeMatch (fold s) (fold p) else likeMatch s p
                pure (vBool (res /= negated))
        else do
          let ci = op `elem` ["~*", "!~*"]
              similar = op `elem` ["similar", "not similar"]
              mode = defaultMode {mDotAll = similar}
          -- SIMILAR TO's pattern operand is the similar_to_escape call; its translation already ran
          slot <- patSlot mode ci Right y
          pure . Just . node . mkExpr tBool $ \m -> do
            operation m
            -- NULL propagates before the matcher: a NULL subject compiles nothing (regex.md §1, §5)
            sv <- exRun x m
            mp <- if isNull sv then Nothing <$ exRun (psExpr slot) m else slotProgram m mode ci Right slot
            case mp of
              Nothing -> pure (nullOf tBool)
              Just p ->
                if isNull sv
                  then pure (nullOf tBool)
                  else do
                    hit <- isMatch m p (if ci then foldText (textOf sv) else textOf sv)
                    pure (vBool (hit /= negated))

isTextLit :: Expr -> Bool
isTextLit e = case unwrap e of
  Lit LString _ -> True
  _ -> False

-- Functions ------------------------------------------------------------------------------------------

-- | Flags: 'i' folds, 'g' global; anything else is 2201B.
parseFlags :: String -> Bool -> String -> Either SqlError (Bool, Bool)
parseFlags fname allowG fl = do
  forM_ fl $ \c -> unless (c `elem` ("ig" :: String)) $ Left (sqlError "2201B" ("invalid regular expression option: \"" ++ [c] ++ "\""))
  when ('g' `elem` fl && not allowG) $ Left (sqlError "22023" (fname ++ "() does not support the \"global\" option"))
  Right ('i' `elem` fl, 'g' `elem` fl)

-- | Every non-overlapping match from a start position, with the global advance (an empty match
-- moves one past its end).
allMatches :: Meter -> Program -> Array Int Char -> Int -> Int -> Bool -> IO [IM.IntMap Int]
allMatches m p a n start global = takeMatches m p a n start global maxBound

-- | At most `limit` non-overlapping matches.
takeMatches :: Meter -> Program -> Array Int Char -> Int -> Int -> Bool -> Int -> IO [IM.IntMap Int]
takeMatches m p a n start global limit = go start limit
  where
    go sp k
      | k <= 0 = pure []
      | sp > n = pure []
      | otherwise = do
          r <- searchFrom m p a n sp IS.empty
          case r of
            Nothing -> pure []
            Just sl ->
              if not global
                then pure [sl]
                else do
                  let s = fromMaybe sp (IM.lookup 0 sl)
                      e = fromMaybe s (IM.lookup 1 sl)
                  rest <- go (if e == s then e + 1 else e) (k - 1)
                  pure (sl : rest)

slice :: String -> Int -> Int -> String
slice s a b = take (b - a) (drop a s)

groupText :: String -> IM.IntMap Int -> Int -> Maybe String
groupText s sl k = do
  a <- IM.lookup (2 * k) sl
  b <- IM.lookup (2 * k + 1) sl
  pure (slice s a b)

-- | Resolve a regex/pattern function, or Nothing.
patternCall :: Resolver -> FuncCall -> IO (Maybe Expression)
patternCall r f = case fName f of
  "like_escape" -> textFn 2 $ \m [p, e] -> vText <$> throwR (likeEscape (textOf p) (textOf e))
  "similar_to_escape" -> do
    when (length (fArgs f) `notElem` [1, 2]) $ throwIO (undefinedFunction "function similar_to_escape does not exist")
    textFnN $ \_ vs -> vText <$> throwR (similarEscape (textOf (head vs)) (fmap textOf (listToMaybe' (drop 1 vs))))
  "regexp_like" -> regexFn 2 3 tBool False $ \m p ci _ s _ -> do
    hit <- isMatch m p (foldIf ci s)
    pure (vBool hit)
  "regexp_replace" -> do
    args <- mapM (\a -> resolve r a (Just tText)) (fArgs f)
    unless (length args `elem` [3, 4] && all ((== KText) . tKind . exType) args) $ throwIO (undefinedFunction "function regexp_replace does not exist")
    flagsConst <- constFlags (drop 3 args)
    slot <- patSlotFor flagsConst (args !! 1)
    let allConst = all exConstant args
    pure . Just $ call tText args $ \m vs -> do
      let [sv, _, rv] = take 3 vs
      (ci, g) <- throwR (parseFlags "regexp_replace" True (maybe "" textOf (listToMaybe' (drop 3 vs))))
      mp <- slotProgram m defaultMode ci Right (slot ci)
      case mp of
        Nothing -> pure (nullOf tText)
        Just p -> do
          let s = textOf sv
              (a, n) = toArr (foldIf ci s)
              tmpl = textOf rv
          ms <- allMatches m p a n 0 g
          forM_ ms $ \_ -> scalarInput m (fromIntegral (utf8Length tmpl))
          guard m
          let out = rebuild s tmpl ms 0
              size = toInteger (utf8Length out)
          when (size > 0x3fffffff) $ throwIO (sqlError "54000" "requested length too large")
          unless (null ms) $ scalarOutput m (fromInteger size) >> guard m
          let _ = allConst
          pure (vText out)
  "regexp_match" -> regexFn 2 3 (tArray tText) False $ \m p ci _ s _ -> do
    let (a, n) = toArr (foldIf ci s)
    r0 <- searchFrom m p a n 0 IS.empty
    case r0 of
      Nothing -> pure (nullOf (tArray tText))
      Just sl -> do
        let v = capArray s p sl
        chargeArray m v
        pure v
  "regexp_count" -> intRegexFn [("start", 1)] 0 $ \m p ci s [start] _ -> do
    let (a, n) = toArr (foldIf ci s)
    ms <- if start - 1 > n then pure [] else allMatches m p a n (start - 1) True
    pure (vInt tI32 (fromIntegral (length ms)))
  "regexp_substr" -> intRegexFn [("start", 1), ("n", 1)] 1 $ \m p ci s [start, nth] [sub] -> do
    let (a, n) = toArr (foldIf ci s)
    ms <- if start - 1 > n then pure [] else takeMatches m p a n (start - 1) True nth
    let k = sub
        maxSub = if pGroups p == 0 then 1 else pGroups p
    pure $ case drop (nth - 1) ms of
      (sl : _) | k <= maxSub -> maybe (nullOf tText) vText (groupText s sl (if pGroups p == 0 then 0 else k))
      _ -> nullOf tText
  "regexp_instr" -> intRegexFn [("start", 1), ("n", 1), ("endoption", 0)] 1 $ \m p ci s [start, nth, endopt] [sub] -> do
    let (a, n) = toArr (foldIf ci s)
    ms <- if start - 1 > n then pure [] else takeMatches m p a n (start - 1) True nth
    let maxSub = if pGroups p == 0 then 1 else pGroups p
        k = if pGroups p == 0 then 0 else sub
    pure $ case drop (nth - 1) ms of
      (sl : _) | sub <= maxSub, Just b <- IM.lookup (2 * k) sl, Just e <- IM.lookup (2 * k + 1) sl -> vInt tI32 (fromIntegral (if endopt == 1 then e + 1 else b + 1))
      _ -> vInt tI32 0
  "regexp_split_to_array" -> regexFn 2 3 (tArray tText) False $ \m p ci _ s _ -> do
    pieces <- splitPieces m p ci s
    pure (textArray pieces)
  "substring" | length (fArgs f) `elem` [2, 3] -> do
    args <- mapM (\a -> resolve r a Nothing) (fArgs f)
    args' <- forM (zip (fArgs f) args) $ \(syn, e) -> if tKind (exType e) == KUnknown then resolve r syn (Just tText) else pure e
    if all ((== KText) . tKind . exType) args'
      then
        if length args' == 2
          then do
            slot <- functionSlot False (args' !! 1)
            pure . Just $ call tText args' $ \m [sv, _] -> do
              mp <- slotProgram m defaultMode False Right slot
              case mp of
                Nothing -> pure (nullOf tText)
                Just p -> do
                  let s = textOf sv
                      (a, n) = toArr s
                  r0 <- searchFrom m p a n 0 IS.empty
                  pure $ case r0 of
                    Nothing -> nullOf tText
                    Just sl -> maybe (nullOf tText) vText (groupText s sl (if pGroups p > 0 then 1 else 0))
          else case (exFolded (args' !! 1), exFolded (args' !! 2)) of
            _ | any (\e -> maybe False isNull (exFolded e)) args' -> pure (Just (constExpr (nullOf tText)))
            (Just pv, Just ev) | not (isNull pv) && not (isNull ev) -> do
              plan <- similarPlan (textOf pv) (textOf ev)
              flag <- newIORef False
              pure . Just $ call tText args' $ \m (sv : _) -> do
                done <- readIORef flag
                unless done $ writeIORef flag True >> chargeN m (fromIntegral (planSize plan) * costRegexCompile)
                runSimilar m plan (textOf sv)
            _ -> pure . Just . (\e -> e {exNode = NCall "substring" args'}) . mkExpr tText $ \m -> do
              operation m
              [sv, pv, ev] <- mapM (\e -> exRun e m) args'
              if isNull pv || isNull ev
                then pure (nullOf tText)
                else do
                  plan <- similarPlan (textOf pv) (textOf ev)
                  chargeN m (fromIntegral (planSize plan) * costRegexCompile)
                  if isNull sv then pure (nullOf tText) else runSimilar m plan (textOf sv)
      else pure Nothing
  _ -> pure Nothing
  where
    listToMaybe' xs = case xs of
      (x : _) -> Just x
      [] -> Nothing
    foldIf ci s = if ci then foldText s else s
    call rt args k = (mkExpr rt $ \m -> do
        operation m
        vs <- mapM (\e -> exRun e m) args
        if any isNull vs then pure (nullOf rt) else k m vs) {exNode = NCall (fName f) args}
    textFn n k = do
      args <- mapM (\a -> resolve r a (Just tText)) (fArgs f)
      unless (length args == n && all ((== KText) . tKind . exType) args) $ throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))
      let allConst = all exConstant args
      pure . Just $ call tText args $ \m vs -> do
        out <- k m vs
        unless allConst $ scalarInput m (fromIntegral (utf8Length (textOf out))) >> guard m
        pure out
    textFnN k = do
      args <- mapM (\a -> resolve r a (Just tText)) (fArgs f)
      unless (all ((== KText) . tKind . exType) args) $ throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))
      let allConst = all exConstant args
      pure . Just $ call tText args $ \m vs -> do
        out <- k m vs
        unless allConst $ scalarInput m (fromIntegral (utf8Length (textOf out))) >> guard m
        pure out
    constFlags fs = case fs of
      [] -> pure (Just "")
      (e : _) -> pure (fmap textOf (exFolded e))
    patSlotFor flagsConst e = do
      let e' = if isNothing flagsConst then e {exFolded = Nothing} else e
      plain <- functionSlot False e'
      folded <- functionSlot True e'
      pure (\ci -> if ci then folded else plain)
    -- (string, pattern [, flags]) functions
    regexFn minA maxA rt allowG k = do
      args <- mapM (\a -> resolve r a (Just tText)) (fArgs f)
      unless (length args >= minA && length args <= maxA && all ((== KText) . tKind . exType) args) $ throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))
      flagsC <- constFlags (drop 2 args)
      slotF <- patSlotFor flagsC (args !! 1)
      pure . Just $ call rt args $ \m vs -> do
        (ci, g) <- throwR (parseFlags (fName f) allowG (maybe "" textOf (listToMaybe' (drop 2 vs))))
        mp <- slotProgram m defaultMode ci Right (slotF ci)
        case mp of
          Nothing -> pure (nullOf rt)
          Just p -> k m p ci g (textOf (head vs)) vs
    -- (string, pattern [, ints … [, flags [, subexpr]]]) with PostgreSQL's argument checks
    intRegexFn intParams nSub k = do
      args0 <- mapM (\a -> stripBpchar <$> resolve r a Nothing) (fArgs f)
      args <- forM (zip3 [0 :: Int ..] (fArgs f) args0) $ \(i, syn, e) -> if tKind (exType e) == KUnknown then resolve r syn (Just (slotType i)) else pure e
      let nInts = length intParams
          total = length args
      unless (total >= 2 && total <= 2 + nInts + 1 + nSub) $ throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))
      forM_ (zip [0 :: Int ..] args) $ \(i, e) -> unless (tKind (exType e) == tKind (slotType i) || (isInteger (slotType i) && isInteger (exType e))) $ throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))
      flagsC <- constFlags (drop (2 + length intParams) (take (3 + length intParams) args))
      slotF <- patSlotFor flagsC (args !! 1)
      pure . Just $ call (if fName f `elem` ["regexp_count", "regexp_instr"] then tI32 else tText) args $ \m vs -> do
        let ints = [if 2 + i < total then fromIntegral (intOf (vs !! (2 + i))) else d | (i, (_, d)) <- zip [0 ..] intParams]
            subs = [if 2 + nInts + 1 + j < total then fromIntegral (intOf (vs !! (2 + nInts + 1 + j))) else 0 | j <- [0 .. nSub - 1]]
            flags = if 2 + nInts < total then textOf (vs !! (2 + nInts)) else ""
        forM_ (zip intParams ints) $ \((pn, _), v) -> do
          let bad = (pn `elem` ["start", "n"] && v < 1) || (pn == "endoption" && v `notElem` [0, 1])
          when bad $ throwIO (sqlError "22023" ("invalid value for parameter \"" ++ pn ++ "\": " ++ show v))
        forM_ subs $ \v -> when (v < 0) $ throwIO (sqlError "22023" ("invalid value for parameter \"subexpr\": " ++ show v))
        (ci, _) <- throwR (parseFlags (fName f) False flags)
        mp <- slotProgram m defaultMode ci Right (slotF ci)
        case mp of
          Nothing -> pure (nullOf tText)
          Just p -> k m p ci (textOf (head vs)) ints subs
      where
        slotType i
          | i < 2 = tText
          | i < 2 + length intParams = tI32
          | i == 2 + length intParams = tText
          | otherwise = tI32
    rebuild s tmpl ms pos = case ms of
      [] -> drop pos s
      (sl : rest) ->
        let a = fromMaybe pos (IM.lookup 0 sl)
            b = fromMaybe a (IM.lookup 1 sl)
         in slice s pos a ++ expand s sl tmpl ++ rebuild s tmpl rest b
    expand s sl t = case t of
      ('\\' : c : rest)
        | c >= '1' && c <= '9' -> fromMaybe "" (groupText s sl (fromEnum c - 48)) ++ expand s sl rest
        | c == '&' -> fromMaybe "" (groupText s sl 0) ++ expand s sl rest
        | c == '\\' -> '\\' : expand s sl rest
        | otherwise -> '\\' : expand s sl (c : rest)
      (c : rest) -> c : expand s sl rest
      [] -> []
    capArray s p sl =
      let items = if pGroups p == 0 then [groupText s sl 0] else [groupText s sl k | k <- [1 .. pGroups p]]
       in Value (tArray tText) (DArray (SqlArr [length items] [1] [maybe (nullOf tText) vText x | x <- items]))
    chargeArray m v = scalarOutput m (payload v) >> guard m
    textArray pieces = Value (tArray tText) (DArray (if null pieces then SqlArr [] [] [] else SqlArr [length pieces] [1] (map vText pieces)))

-- | The pieces between matches (regex.md §8c), degenerate matches ignored.
splitPieces :: Meter -> Program -> Bool -> String -> IO [String]
splitPieces m p ci s = do
  let (a, n) = toArr (if ci then foldText s else s)
  ms <- allMatches m p a n 0 True
  let go _ prevEnd [] = [drop prevEnd s]
      go lastE prevEnd (sl : rest) =
        let st = fromMaybe 0 (IM.lookup 0 sl)
            en = fromMaybe st (IM.lookup 1 sl)
         in if st >= n || en <= lastE
              then go (max lastE en) prevEnd rest
              else slice s prevEnd st : go en en rest
  pure (go 0 0 ms)

-- | The SIMILAR substring (regex.md §8f.3): its compiled programs.
data SimilarPlan = SimWhole Program | SimTwo Program Program | SimThree Program Program Program Program

planSize :: SimilarPlan -> Int
planSize = \case
  SimWhole p -> pSize p
  SimTwo a b -> pSize a + pSize b
  SimThree a b c d -> pSize a + pSize b + pSize c + pSize d

similarPlan :: String -> String -> IO SimilarPlan
similarPlan pat esc = do
  translated <- throwR (similarEscape pat (Just esc))
  let body = drop 4 (take (length translated - 2) translated)
      dotall = defaultMode {mDotAll = True}
      comp w t = throwR (compileWrapped w dotall t)
  case splitParts body of
    [_] -> SimWhole <$> comp WrapPlain ("^(?:" ++ body ++ ")$")
    [t1, t2] -> SimTwo <$> comp WrapLeftGate ("(?:" ++ t1 ++ ")") <*> comp WrapLeftGate ("(?:" ++ t2 ++ ")$")
    (t1 : t2 : t3 : _) ->
      SimThree
        <$> comp WrapLeftGate ("(?:" ++ t1 ++ ")")
        <*> comp WrapLeftGate ("(?:" ++ t2 ++ ")(?:" ++ t3 ++ ")$")
        <*> comp WrapLeftGate ("(?:" ++ t2 ++ ")")
        <*> comp WrapRightGate ("(?:" ++ t3 ++ ")$")
    [] -> SimWhole <$> comp WrapPlain "^$"
  where
    splitParts b = go b ""
      where
        go str acc = case str of
          [] -> [reverse acc]
          _ | take 8 str == "){1,1}?(" -> reverse acc : go (drop 8 str) ""
          _ | take 9 str == "){1,1}(?:" -> reverse acc : go (drop 9 str) ""
          (c : rest) -> go rest (c : acc)

runSimilar :: Meter -> SimilarPlan -> String -> IO Value
runSimilar m plan s = do
  let (a, n) = toArr s
  case plan of
    SimWhole p -> do
      hit <- searchFrom m p a n 0 IS.empty
      pure (if isJust hit then vText s else nullOf tText)
    SimTwo pA pB -> do
      e1 <- endsRun m pA a n (IS.singleton 0)
      rb <- searchFrom m pB a n 0 e1
      pure $ case rb of
        Nothing -> nullOf tText
        Just sl -> vText (drop (fromMaybe 0 (IM.lookup 0 sl)) s)
    SimThree pA pB pC pD -> do
      e1 <- endsRun m pA a n (IS.singleton 0)
      rb <- searchFrom m pB a n 0 e1
      case rb of
        Nothing -> pure (nullOf tText)
        Just sl -> do
          let i = fromMaybe 0 (IM.lookup 0 sl)
          e2 <- endsRun m pC a n (IS.singleton i)
          rd <- searchFrom m pD a n 0 e2
          pure $ case rd of
            Nothing -> nullOf tText
            Just sl2 -> vText (slice s i (fromMaybe n (IM.lookup 0 sl2)))

-- | The regex set-returning functions (regex.md §8c): (column type, row generator).
regexSrf :: String -> [Expression] -> IO (SqlType, Meter -> [Value] -> ([Value] -> IO Bool) -> IO ())
regexSrf name args = do
  unless (length args `elem` [2, 3] && all ((== KText) . tKind . exType) args) $ throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
  let constFl = all (\e -> exConstant e || isJust (exFolded e)) (drop 2 args)
      pe = if constFl then args !! 1 else (args !! 1) {exFolded = Nothing}
  plain <- functionSlot False pe
  folded <- functionSlot True pe
  let rt = if name == "regexp_matches" then tArray tText else tText
      gen m vals emit = do
        operation m
        if any isNull vals
          then pure ()
          else do
            (ci, g) <- throwR (parseFlags name (name == "regexp_matches") (maybe "" textOf (case drop 2 vals of (x : _) -> Just x; [] -> Nothing)))
            mp <- slotProgram m defaultMode ci Right (if ci then folded else plain)
            case mp of
              Nothing -> pure ()
              Just p -> do
                let s = textOf (head vals)
                rows <-
                  if name == "regexp_matches"
                    then do
                      let (a, n) = toArr (if ci then foldText s else s)
                      ms <- takeMatches m p a n 0 g (if g then maxBound else 1)
                      let arrs = [capArr s p sl | sl <- ms]
                      mapM_ (\v -> scalarInput m (payload v) >> guard m) arrs
                      scalarReserve m (sum (map payload arrs))
                      pure arrs
                    else map vText <$> splitPieces m p ci s
                let go [] = pure ()
                    go (v : rest) = do
                      chargeN m costGeneratedRow
                      c <- emit [v]
                      when c (go rest)
                go rows
  pure (rt, gen)
  where
    capArr s p sl =
      let items = if pGroups p == 0 then [groupText s sl 0] else [groupText s sl k | k <- [1 .. pGroups p]]
       in Value (tArray tText) (DArray (SqlArr [length items] [1] [maybe (nullOf tText) vText x | x <- items]))

_unusedPat :: (Maybe Int -> Bool, Maybe Int -> Bool)
_unusedPat = (isNothing, isJust)
