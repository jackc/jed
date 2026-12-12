-- | Hand-written recursive-descent parser for the shared grammar (spec/grammar/grammar.ebnf).
-- Keywords are not reserved: every decision is positional, as in the other cores.
module Jed.Parser
  ( parseStatement
  , parseExpression
  , renderTokens
  , Parsed (..)
  , FromSpan (..)
  , nestingOf
  , StarSpan (..)
  , parseSpans
  ) where

import Control.Monad (unless, when)
import Data.Array
import Data.Char (isDigit, toLower)
import Data.List (isPrefixOf)
import qualified Data.Map.Strict as M
import Data.Maybe (isJust, isNothing)
import qualified Data.Set as S
import Jed.Ast
import Jed.Gen.Keywords (reservedKeywords)
import Jed.Error
import Jed.Lexer

data PS = PS {psToks :: !(Array Int Token), psAt :: !Int, psDepth :: !Int, psMaxDepth :: !Int, psCtes :: [Name], psSpans :: [FromSpan], psStars :: [StarSpan]}

-- | A `*` / `rel.*` select item's token span [from, to) within its SELECT (views.md §5).
data StarSpan = StarSpan {ssSelect :: Select, ssItem :: Int, ssFrom :: Int, ssTo :: Int}

-- | A FROM table item's token span, for the token edits of a rename (views.md §7): the name's last
-- token, where its alias ends, and its column alias list's parentheses. @fsCte@ when the name is
-- unqualified and a CTE of that name is in scope (the item binds the CTE, not a relation).
data FromSpan = FromSpan
  { fsName :: QName
  , fsNameTok :: Int
  , fsAliasEnd :: Int
  , fsAlias :: Maybe Name
  , fsList :: Maybe (Int, Int) -- ^ the alias list's '(' and ')' token indexes
  , fsListNames :: [Name]
  , fsCte :: Bool
  , fsDepth :: Int -- ^ the nesting depth the reference is parsed at (views.md §4.1)
  }

newtype P a = P {runP :: PS -> Either SqlError (a, PS)}

instance Functor P where
  fmap f (P g) = P $ \s -> case g s of
    Left e -> Left e
    Right (a, s') -> Right (f a, s')

instance Applicative P where
  pure a = P $ \s -> Right (a, s)
  P f <*> P g = P $ \s -> case f s of
    Left e -> Left e
    Right (h, s') -> case g s' of
      Left e -> Left e
      Right (a, s'') -> Right (h a, s'')

instance Monad P where
  P g >>= k = P $ \s -> case g s of
    Left e -> Left e
    Right (a, s') -> runP (k a) s'

data Parsed = Parsed {parsedStatement :: Statement}

failP :: SqlError -> P a
failP e = P $ \_ -> Left e

syntax :: String -> P a
syntax m = failP (syntaxError m)

-- | Try a parser; on failure restore position and return Nothing.
attempt :: P a -> P (Maybe a)
attempt (P g) = P $ \s -> case g s of
  Left _ -> Right (Nothing, s)
  Right (a, s') -> Right (Just a, s')

getAt :: P Int
getAt = P $ \s -> Right (psAt s, s)

setAt :: Int -> P ()
setAt i = P $ \s -> Right ((), s {psAt = i})

tokAt :: Int -> P Token
tokAt i = P $ \s -> let (_, hi) = bounds (psToks s) in Right (psToks s ! min i hi, s)

peek :: P Token
peek = getAt >>= tokAt

ahead :: Int -> String -> P Bool
ahead d sp = do
  a <- getAt
  t <- tokAt (a + d)
  pure (tokIs sp t)

tokIs :: String -> Token -> Bool
tokIs sp t = (tKind t == TWord || tKind t == TSym) && tText t == sp

is :: String -> P Bool
is sp = tokIs sp <$> peek

isAny :: [String] -> P Bool
isAny sps = do
  t <- peek
  pure (any (`tokIs` t) sps)

advance :: P Token
advance = do
  t <- peek
  a <- getAt
  setAt (a + 1)
  pure t

take' :: String -> P Bool
take' sp = do
  b <- is sp
  when b (() <$ advance)
  pure b

expect :: String -> P ()
expect sp = do
  ok <- take' sp
  unless ok $ do
    t <- peek
    syntax ("syntax error at or near \"" ++ (if tKind t == TEnd then "end of input" else tText t) ++ "\" (expected " ++ sp ++ ")")

enter :: P ()
enter = P $ \s ->
  if psDepth s + 1 > 256
    then Left (sqlError "54001" "statement too complex: nesting depth exceeds the maximum of 256")
    else Right ((), s {psDepth = psDepth s + 1, psMaxDepth = max (psDepth s + 1) (psMaxDepth s)})

leave :: P ()
leave = P $ \s -> Right ((), s {psDepth = psDepth s - 1})

-- | The current nesting depth, and a set that enforces MAX_EXPR_DEPTH (cost.md §7).
getDepth :: P Int
getDepth = P $ \s -> Right (psDepth s, s)

setDepth :: Int -> P ()
setDepth d = P $ \s ->
  if d > 256
    then Left (sqlError "54001" "statement too complex: nesting depth exceeds the maximum of 256")
    else Right ((), s {psDepth = d, psMaxDepth = max d (psMaxDepth s)})

nested :: P a -> P a
nested p = do
  enter
  r <- p
  leave
  pure r

isNameTok :: Token -> Bool
isNameTok t = tKind t == TWord || tKind t == TName

identifier :: P Name
identifier = do
  t <- peek
  unless (isNameTok t) $ syntax ("syntax error at or near \"" ++ tText t ++ "\" (expected identifier)")
  _ <- advance
  pure (tText t)

-- Entry points -----------------------------------------------------------------------------------

parseStatement :: String -> Result Statement
parseStatement sql = do
  toks <- scan sql
  let arr = listArray (0, length toks - 1) toks
  (st, s) <- runP top (PS arr 0 0 0 [] [] [])
  let _ = s
  pure st
  where
    top = do
      st <- statement
      _ <- take' ";"
      t <- peek
      unless (tKind t == TEnd) $ syntax ("syntax error at or near \"" ++ tText t ++ "\"")
      pure st

parseExpression :: String -> Result Expr
parseExpression sql = do
  toks <- scan sql
  let arr = listArray (0, length toks - 1) toks
  (e, _) <- runP (expression 0 <* endP) (PS arr 0 0 0 [] [] [])
  pure e
  where
    endP = do
      t <- peek
      unless (tKind t == TEnd) $ syntax ("syntax error at or near \"" ++ tText t ++ "\"")

-- | The nesting facts of a text (views.md §4.1): the deepest level its parse reached and the depth
-- of each relation reference (a CTE reference excluded). As a view body (@asBody@) the parse counts
-- the body's own subquery level.
nestingOf :: Bool -> String -> Maybe (Int, [(Name, Int)])
nestingOf asBody sql = case scan sql of
  Left _ -> Nothing
  Right toks ->
    let arr = listArray (0, length toks - 1) toks
        p = if asBody then nested statement else statement
     in case runP p (PS arr 0 0 0 [] [] []) of
          Left _ -> Nothing
          Right (_, s) -> Just (psMaxDepth s, [(last (fsName f), fsDepth f) | f <- psSpans s, not (fsCte f)])

-- | Parse a stored query body and report its tokens and FROM table spans (in token order).
parseSpans :: String -> Result (Statement, [Token], [FromSpan], [StarSpan])
parseSpans sql = do
  toks <- scan sql
  let arr = listArray (0, length toks - 1) toks
  (st, s) <- runP (statement <* endP) (PS arr 0 0 0 [] [] [])
  pure (st, toks, reverse (psSpans s), reverse (psStars s))
  where
    endP = do
      _ <- take' ";"
      t <- peek
      unless (tKind t == TEnd) $ syntax ("syntax error at or near \"" ++ tText t ++ "\"")

-- | The file-format token rendering of retained definitions (never pretty-printed from an AST).
renderTokens :: [Token] -> String
renderTokens = unwords . map one
  where
    one t = case tKind t of
      TWord -> tText t
      TName -> "\"" ++ concatMap (\c -> if c == '"' then "\"\"" else [c]) (tText t) ++ "\""
      TString -> "'" ++ concatMap (\c -> if c == '\'' then "''" else [c]) (tText t) ++ "'"
      TInteger -> tText t
      TDecimal -> renderDecimalToken (tText t)
      TParam -> "$" ++ tText t
      TSym -> tText t
      TEnd -> ""

renderDecimalToken :: String -> String
renderDecimalToken raw =
  let (mant, ex) = break (\c -> c == 'e' || c == 'E') raw
      expo = case ex of
        (_ : '-' : ds) -> negate (read ds :: Integer)
        (_ : '+' : ds) -> read ds
        (_ : ds) -> read ds
        [] -> 0
      (ip, fp) = break (== '.') mant
      frac = drop 1 fp
      digits0 = ip ++ frac
      scale0 = toInteger (length frac) - expo
      (digits1, scale1) = if scale0 < 0 then (digits0 ++ replicate (fromInteger (negate scale0)) '0', 0) else (digits0, scale0)
      digits2 = if scale1 > toInteger (length digits1) then replicate (fromInteger scale1 - length digits1) '0' ++ digits1 else digits1
      split = length digits2 - fromInteger scale1
   in take split digits2 ++ "." ++ drop split digits2

sliceText :: Int -> Int -> P String
sliceText from to = P $ \s -> Right (renderTokens [psToks s ! i | i <- [from .. to - 1]], s)

storedExpression :: P Expr
storedExpression = do
  start <- getAt
  e <- expression 0
  end <- getAt
  txt <- sliceText start end
  pure (Stored txt e)

-- Statements ------------------------------------------------------------------------------------

statement :: P Statement
statement = do
  t <- peek
  qs <- queryStart
  if
    | tokIs "analyze" t -> do
        _ <- advance
        tbl <- qualifiedName
        cols <- do
          p <- take' "("
          if p then names <* expect ")" else pure []
        pure (SAnalyze tbl cols)
    | tokIs "explain" t -> advance >> explain
    | tokIs "reindex" t -> advance >> reindex
    | tokIs "refresh" t -> do
        _ <- advance
        expect "materialized"
        expect "view"
        conc <- take' "concurrently"
        n <- qualifiedName
        wd <- do
          wt <- take' "with"
          if wt
            then do
              no <- take' "no"
              expect "data"
              pure (not no)
            else pure True
        pure (SRefreshMatview n conc wd)
    | qs -> query
    | tokIs "create" t -> advance >> create
    | tokIs "drop" t -> advance >> drop'
    | tokIs "alter" t -> advance >> alter
    | tokIs "insert" t -> advance >> insert
    | tokIs "update" t -> advance >> update
    | tokIs "delete" t -> advance >> delete
    | tokIs "merge" t -> advance >> merge
    | tokIs "begin" t -> do
        _ <- advance
        _ <- take' "work"
        _ <- take' "transaction"
        ro <- readOnly
        pure (STransaction "begin" Nothing ro)
    | tokIs "start" t -> do
        _ <- advance
        expect "transaction"
        ro <- readOnly
        pure (STransaction "begin" Nothing ro)
    | tokIs "commit" t || tokIs "end" t -> do
        _ <- advance
        _ <- take' "work"
        _ <- take' "transaction"
        pure (STransaction "commit" Nothing False)
    | tokIs "rollback" t || tokIs "abort" t -> do
        _ <- advance
        _ <- take' "work"
        _ <- take' "transaction"
        to <- take' "to"
        if to
          then do
            savepointKeyword
            n <- identifier
            pure (STransaction "rollback_to" (Just n) False)
          else pure (STransaction "rollback" Nothing False)
    | tokIs "savepoint" t -> do
        _ <- advance
        n <- identifier
        pure (STransaction "savepoint" (Just n) False)
    | tokIs "release" t -> do
        _ <- advance
        savepointKeyword
        n <- identifier
        pure (STransaction "release" (Just n) False)
    | otherwise -> syntax ("syntax error at or near \"" ++ tText t ++ "\"")

savepointKeyword :: P ()
savepointKeyword = do
  s <- is "savepoint"
  a <- getAt
  n <- tokAt (a + 1)
  when (s && isNameTok n) (() <$ advance)

readOnly :: P Bool
readOnly = do
  r <- take' "read"
  if not r
    then pure False
    else do
      o <- take' "only"
      if o then pure True else expect "write" >> pure False

queryStart :: P Bool
queryStart = do
  a <- getAt
  let skip i = do
        t <- tokAt i
        if tokIs "(" t && tKind t /= TEnd then skip (i + 1) else pure i
  n <- skip a
  t <- tokAt n
  t1 <- tokAt (n + 1)
  pure (tokIs "with" t || tokIs "select" t || (tokIs "values" t && tokIs "(" t1))

-- | A query expression at the current depth (a statement's own query adds no level; a subquery,
-- a parenthesized operand and each set-operation step do — cost.md §7).
query :: P Statement
query = do
  w <- take' "with"
  if w
    then withClause
    else do
      base <- getDepth
      first <- intersectQ
      let loop res = do
            u <- isAny ["union", "except"]
            if not u
              then setDepth base >> pure res
              else do
                -- each chained UNION / EXCEPT is one more set-operation level
                getDepth >>= setDepth . (+ 1)
                k <- tText <$> advance
                al <- take' "all"
                unless al (() <$ take' "distinct")
                right <- intersectQ
                when (isInto right) $ syntax "INTO is only allowed on first SELECT of UNION/INTERSECT/EXCEPT"
                pure ()
                loop (mapInto res (\q -> SSetOp q right k al))
      result <- loop first
      (ord', lim, off) <- suffix
      if null ord' && isNothing lim && isNothing off
        then pure result
        else foldTail result ord' lim off

isInto :: Statement -> Bool
isInto = \case
  SCreateTable {ctQuery = Just _, ctColumns = []} -> True
  _ -> False

-- | Apply a rewrite to the query inside a SELECT … INTO wrapper, or to the statement itself.
mapInto :: Statement -> (Statement -> Statement) -> Statement
mapInto st f = case st of
  c@SCreateTable {ctQuery = Just q} | isInto st -> c {ctQuery = Just (f q)}
  _ -> f st

foldTail :: Statement -> [Order] -> Maybe Expr -> Maybe Expr -> P Statement
foldTail result ord' lim off
  | isInto result = case result of
      c@SCreateTable {ctQuery = Just q} -> do
        q' <- foldTail q ord' lim off
        pure c {ctQuery = Just q'}
      _ -> pure result
  | otherwise = do
      let (po, pl, poff) = case result of
            SSelect s -> (selOrder s, selLimit s, selOffset s)
            SValues _ o l f -> (o, l, f)
            SQueryTail _ o l f -> (o, l, f)
            _ -> ([], Nothing, Nothing)
      when (not (null po) && not (null ord')) $ syntax "multiple ORDER BY clauses not allowed"
      when (isJust pl && isJust lim) $ syntax "multiple LIMIT clauses not allowed"
      when (isJust poff && isJust off) $ syntax "multiple OFFSET clauses not allowed"
      case result of
        SSelect s | null (selOrder s) && isNothing (selLimit s) && isNothing (selOffset s) ->
          pure (SSelect s {selOrder = ord', selLimit = lim, selOffset = off})
        SValues rows [] Nothing Nothing -> pure (SValues rows ord' lim off)
        SQueryTail q o l f -> pure (SQueryTail q (if null o then ord' else o) (orElse l lim) (orElse f off))
        _ -> pure (SQueryTail result ord' lim off)
  where
    orElse a b = case a of Just _ -> a; Nothing -> b

intersectQ :: P Statement
intersectQ = do
  base <- getDepth
  first <- queryOperand
  let loop res = do
        i <- take' "intersect"
        if not i
          then setDepth base >> pure res
          else do
            getDepth >>= setDepth . (+ 1)
            al <- take' "all"
            unless al (() <$ take' "distinct")
            right <- queryOperand
            when (isInto right) $ syntax "INTO is only allowed on first SELECT of UNION/INTERSECT/EXCEPT"
            loop (mapInto res (\q -> SSetOp q right "intersect" al))
  loop first

queryOperand :: P Statement
queryOperand = do
  p <- take' "("
  if p
    then do
      -- each parenthesis around a query is one nesting level
      q <- nested query
      expect ")"
      pure q
    else do
      s <- is "select"
      v <- is "values"
      if
        | s -> select
        | v -> values
        | otherwise -> do
            t <- peek
            syntax ("syntax error at or near \"" ++ tText t ++ "\"")

-- | A nested query (a scalar / EXISTS / IN subquery, a derived table, a view or CTAS body): one level.
subquery :: P Statement
subquery = nested readQuery

readQuery :: P Statement
readQuery = do
  r <- query
  when (isInto r) $ syntax "SELECT ... INTO is not allowed here"
  pure r

withClause :: P Statement
withClause = do
  rec' <- take' "recursive"
  saved <- P $ \st -> Right (psCtes st, st)
  let pushCte n = P $ \st -> Right ((), st {psCtes = n : psCtes st})
      cte = do
        n <- identifier
        when rec' (pushCte n)
        cols <- optionalNames
        expect "as"
        mat <- do
          m <- take' "materialized"
          if m
            then pure (Just "materialized")
            else do
              nt <- take' "not"
              if nt then expect "materialized" >> pure (Just "not_materialized") else pure Nothing
        expect "("
        body <- nested statement
        expect ")"
        unless (isQueryOrDml body) $ syntax "CTE requires query or data-modifying statement"
        search <- do
          s <- take' "search"
          if not s
            then pure Nothing
            else do
              br <- take' "breadth"
              unless br (expect "depth")
              expect "first"
              expect "by"
              by <- names
              expect "set"
              out <- identifier
              pure (Just (br, by, out))
        cyc <- do
          c <- take' "cycle"
          if not c
            then pure Nothing
            else do
              by <- names
              expect "set"
              mark <- identifier
              to <- take' "to"
              (v, o) <-
                if to
                  then do
                    v <- cycleConstant
                    expect "default"
                    o <- cycleConstant
                    pure (v, o)
                  else pure (Lit LWord "true", Lit LWord "false")
              expect "using"
              path <- identifier
              pure (Just (by, mark, v, o, path))
        unless rec' (pushCte n)
        pure (Cte n cols mat body search cyc)
      ctesLoop acc = do
        c <- cte
        more <- take' ","
        if more then ctesLoop (c : acc) else pure (reverse (c : acc))
  ctes <- ctesLoop []
  body <- statement
  P $ \st -> Right ((), st {psCtes = saved})
  case body of
    SWith {} -> syntax "multiple WITH clauses not allowed"
    _ -> pure ()
  if isInto body
    then pure (mapInto body (SWith rec' ctes))
    else do
      unless (isQueryOrDml body) $ syntax "WITH requires query or data-modifying statement"
      pure (SWith rec' ctes body)

cycleConstant :: P Expr
cycleConstant = do
  s <- isAny ["-", "+"]
  when s $ syntax "CYCLE mark requires an unsigned constant"
  v <- primary
  case v of
    Lit {} -> pure v
    Cast (Lit {}) _ -> pure v
    _ -> syntax "CYCLE mark requires a constant"

explain :: P Statement
explain = do
  an <- take' "analyze"
  (analyze', verbose, costs, lane) <-
    if an
      then pure (True, False, True, False)
      else do
        p <- is "("
        qs <- queryStart
        if p && not qs
          then do
            _ <- advance
            let loop seen (a, v, c, l) = do
                  opt <- identifier
                  when (S.member opt seen) $ syntax "duplicate EXPLAIN option"
                  val <- do
                    t <- take' "true"
                    o <- if t then pure True else take' "on"
                    if t || o
                      then pure True
                      else do
                        f <- take' "false"
                        f2 <- if f then pure True else take' "off"
                        pure (not f2)
                  flags <- case opt of
                    "analyze" -> pure (val, v, c, l)
                    "verbose" -> pure (a, val, c, l)
                    "costs" -> pure (a, v, val, l)
                    "lane" -> pure (a, v, c, val)
                    _ -> syntax ("unrecognized EXPLAIN option \"" ++ opt ++ "\"")
                  more <- take' ","
                  if more then loop (S.insert opt seen) flags else pure flags
            r <- loop S.empty (False, False, True, False)
            expect ")"
            pure r
          else pure (False, False, True, False)
  bad <- isAny ["explain", "analyze"]
  when bad $ syntax "invalid EXPLAIN statement prefix"
  inner <- statement
  let ok = isQueryOrDml inner || case inner of SCreateTable {ctQuery = Just _} -> True; SCreateMatview {} -> True; _ -> False
  unless ok $ syntax "statement cannot be explained"
  pure (SExplain inner analyze' verbose costs lane)

select :: P Statement
select = do
  expect "select"
  fromNext <- ahead 1 "from"
  t1 <- do
    a <- getAt
    tokAt (a + 1)
  isDistinct <- is "distinct"
  distinct <-
    if isDistinct && not fromNext && tKind t1 /= TEnd
      then advance >> pure True
      else pure False
  distinctOn <-
    if distinct
      then do
        on <- is "on"
        p <- ahead 1 "("
        if on && p
          then do
            _ <- advance
            expect "("
            es <- expressionList
            expect ")"
            pure es
          else pure []
      else pure []
  unless distinct $ do
    a <- is "all"
    nxt <- ahead 1 "from"
    when (a && not nxt) (() <$ advance)
  spanned <- spannedItems
  let items' = map (\(i, _, _) -> i) spanned
  into <- do
    i <- take' "into"
    if not i
      then pure Nothing
      else do
        dotNext <- ahead 1 "."
        tmp <-
          if dotNext
            then pure False
            else do
              a <- take' "temporary"
              b <- if a then pure True else take' "temp"
              pure b
        u <- take' "unlogged"
        when u $ failP (featureNotSupported "unlogged SELECT INTO is not supported")
        dotNext2 <- ahead 1 "."
        unless dotNext2 (() <$ take' "table")
        n <- qualifiedName
        pure (Just (tmp, n))
  from <- do
    f <- take' "from"
    if f then fromList else pure []
  when (null from && any isBareStar items') $ syntax "SELECT * with no tables specified is not valid"
  where' <- optionalClause "where" (expression 0)
  (group, hasGroup) <- do
    g <- take' "group"
    if g
      then do
        expect "by"
        _ <- take' "all"
        gs <- sepBy1 groupingTerm
        pure (gs, True)
      else pure ([], False)
  having <- optionalClause "having" (expression 0)
  windows <- do
    w <- take' "window"
    if w
      then sepBy1 $ do
        n <- identifier
        expect "as"
        expect "("
        ws <- windowSpec
        expect ")"
        pure (n, ws)
      else pure []
  let sel = Select items' where' [] Nothing Nothing distinct from group having distinctOn windows hasGroup
      stars = [StarSpan sel k a b | (k, (Item (Star _) _, a, b)) <- zip [0 ..] spanned]
  P $ \st -> Right ((), st {psStars = reverse stars ++ psStars st})
  case into of
    Nothing -> pure (SSelect sel)
    Just (tmp, n) -> pure (SCreateTable n tmp False [] [] (Just (SSelect sel)) [] Nothing True)
  where
    isBareStar (Item (Star []) _) = True
    isBareStar _ = False

optionalClause :: String -> P a -> P (Maybe a)
optionalClause kw p = do
  b <- take' kw
  if b then Just <$> p else pure Nothing

sepBy1 :: P a -> P [a]
sepBy1 p = go []
  where
    go acc = do
      x <- p
      more <- take' ","
      if more then go (x : acc) else pure (reverse (x : acc))

windowSpec :: P WindowSpec
windowSpec = do
  stop <- isAny [")", "partition", "order", "rows", "range", "groups"]
  base <- if stop then pure Nothing else Just <$> identifier
  partition <- do
    p <- take' "partition"
    if p then expect "by" >> sepBy1 (expression 0) else pure []
  order <- do
    o <- take' "order"
    if o then expect "by" >> sepBy1 orderTerm else pure []
  fr <- do
    m <- isAny ["rows", "range", "groups"]
    if not m
      then pure Nothing
      else do
        mode <- tText <$> advance
        btw <- take' "between"
        (st, en) <-
          if btw
            then do
              s <- frameBound
              expect "and"
              e <- frameBound
              pure (s, e)
            else do
              s <- frameBound
              pure (s, FrameBound "current" Nothing)
        ex <- do
          e <- take' "exclude"
          if not e
            then pure "none"
            else do
              c <- take' "current"
              if c
                then expect "row" >> pure "current"
                else do
                  g <- take' "group"
                  if g
                    then pure "group"
                    else do
                      ti <- take' "ties"
                      if ti then pure "ties" else expect "no" >> expect "others" >> pure "none"
        pure (Just (WindowFrame mode st en ex))
  pure (WindowSpec base partition order fr)

frameBound :: P FrameBound
frameBound = do
  c <- take' "current"
  if c
    then expect "row" >> pure (FrameBound "current" Nothing)
    else do
      u <- take' "unbounded"
      if u
        then do
          p <- take' "preceding"
          if p then pure (FrameBound "unbounded_preceding" Nothing) else expect "following" >> pure (FrameBound "unbounded_following" Nothing)
        else do
          v <- expression 31
          p <- take' "preceding"
          if p then pure (FrameBound "preceding" (Just v)) else expect "following" >> pure (FrameBound "following" (Just v))

orderTerm :: P Order
orderTerm = do
  e <- expression 0
  d <- take' "desc"
  unless d (() <$ take' "asc")
  nf <- nullsClause
  pure (Order e d nf)

nullsClause :: P (Maybe Bool)
nullsClause = do
  n <- take' "nulls"
  if not n
    then pure Nothing
    else do
      f <- take' "first"
      if f then pure (Just True) else expect "last" >> pure (Just False)

groupingTerm :: P Expr
groupingTerm = nested $ do
  gs <- is "grouping"
  sets <- ahead 1 "sets"
  if gs && sets
    then do
      _ <- advance
      _ <- advance
      expect "("
      e <- is ")"
      ts <- if e then pure [] else sepBy1 groupingTerm
      expect ")"
      pure (call "$grouping_sets" ts)
    else do
      rc <- isAny ["rollup", "cube"]
      p <- ahead 1 "("
      if rc && p
        then do
          k <- tText <$> advance
          expect "("
          e <- is ")"
          ts <- if e then pure [] else sepBy1 groupingTerm
          expect ")"
          pure (call ('$' : k) ts)
        else do
          o <- is "("
          c <- ahead 1 ")"
          if o && c
            then advance >> advance >> pure (call "$grouping_tuple" [])
            else do
              parenthesized <- is "("
              e <- expression 0
              case e of
                RowCtor vs | parenthesized -> pure (call "$grouping_tuple" vs)
                _ -> pure e

items :: P [Item]
items = map (\(i, _, _) -> i) <$> spannedItems

-- | The select list with each item's token span.
spannedItems :: P [(Item, Int, Int)]
spannedItems = sepBy1 $ do
  from <- getAt
  it <- oneItem
  to <- getAt
  pure (it, from, to)

oneItem :: P Item
oneItem = do
  st <- take' "*"
  e <- if st then pure (Star []) else expression 0
  a <- take' "as"
  alias <-
    if a
      then Just <$> identifier
      else do
        t <- peek
        if tKind t == TName || (tKind t == TWord && not (noBareLabel (tText t)))
          then Just <$> identifier
          else pure Nothing
  case (e, alias) of
    (Star _, Just _) -> syntax "syntax error at or near alias of *"
    _ -> pure (Item e alias)

noBareLabel :: String -> Bool
noBareLabel w =
  w
    `S.member` S.fromList
      [ "array", "as", "char", "character", "create", "day", "except", "fetch", "filter", "for", "from", "grant", "group", "having"
      , "hour", "intersect", "into", "isnull", "limit", "minute", "month", "notnull", "offset", "on", "order", "over", "overlaps"
      , "precision", "returning", "second", "to", "union", "varying", "where", "window", "with", "within", "without", "year"
      ]

clauseWord :: String -> Bool
clauseWord w =
  w
    `S.member` S.fromList
      [ "from", "where", "group", "having", "window", "order", "limit", "offset", "union", "except", "intersect", "fetch"
      , "join", "inner", "left", "right", "full", "cross", "natural", "on", "using", "returning", "set", "with", "for"
      ]

suffix :: P ([Order], Maybe Expr, Maybe Expr)
suffix = do
  o <- take' "order"
  ords <- if o then expect "by" >> sepBy1 orderTerm else pure []
  let loop (lim, off, hl, ho) = do
        l <- is "limit"
        f <- is "offset"
        if l
          then do
            _ <- advance
            when hl $ syntax "multiple LIMIT clauses not allowed"
            al <- take' "all"
            v <- if al then pure Nothing else Just <$> expression 0
            loop (v, off, True, ho)
          else
            if f
              then do
                _ <- advance
                when ho $ syntax "multiple OFFSET clauses not allowed"
                v <- expression 0
                loop (lim, Just v, hl, True)
              else pure (lim, off)
  (lim, off) <- loop (Nothing, Nothing, False, False)
  pure (ords, lim, off)

values :: P Statement
values = do
  expect "values"
  rows <- valueRows
  pure (SValues rows [] Nothing Nothing)

valueRows :: P [[Expr]]
valueRows = sepBy1 $ do
  expect "("
  es <- expressionList
  expect ")"
  pure es

expressionList :: P [Expr]
expressionList = sepBy1 (expression 0)

names :: P [Name]
names = sepBy1 identifier

optionalNames :: P [Name]
optionalNames = do
  p <- take' "("
  if p then names <* expect ")" else pure []

qualifiedName :: P QName
qualifiedName = do
  f <- identifier
  let loop acc = do
        d <- take' "."
        if d then identifier >>= \n -> loop (n : acc) else pure (reverse acc)
  loop [f]

fromList :: P [From]
fromList = sepBy1 joined

joined :: P From
joined = do
  left <- source
  let loop l = do
        j <- isAny ["join", "inner", "left", "right", "full", "cross", "natural"]
        if not j
          then pure l
          else do
            natural <- take' "natural"
            kind <- do
              lf <- take' "left"
              if lf
                then take' "outer" >> pure "left"
                else do
                  r <- take' "right"
                  if r
                    then take' "outer" >> pure "right"
                    else do
                      f <- take' "full"
                      if f
                        then take' "outer" >> pure "full"
                        else do
                          c <- take' "cross"
                          if c
                            then do
                              when natural $ syntax "NATURAL CROSS JOIN is not allowed"
                              pure "cross"
                            else take' "inner" >> pure "inner"
            expect "join"
            right <- source
            (on, using) <-
              if not natural && kind /= "cross"
                then do
                  o <- take' "on"
                  if o
                    then do
                      e <- expression 0
                      pure (Just e, [])
                    else do
                      expect "using"
                      expect "("
                      ns <- names
                      expect ")"
                      pure (Nothing, ns)
                else pure (Nothing, [])
            loop (FJoin l right kind on using natural)
  loop left

source :: P From
source = do
  lateral <- take' "lateral"
  p <- take' "("
  if p
    then do
      sqs <- sourceQueryStart
      if sqs
        then do
          q <- subquery
          expect ")"
          al <- sourceAlias
          cols <- optionalNames
          pure (FDerived q al cols lateral)
        else do
          when lateral $ syntax "LATERAL requires a query or table function"
          -- a parenthesized join group is one query-nesting level (grammar.md §15)
          inner <- nested joined
          expect ")"
          case inner of
            FJoin {} -> pure ()
            FGrouped {} -> pure ()
            _ -> syntax "syntax error at or near \")\""
          al <- sourceAlias
          cols <- if isJust al then optionalNames else pure []
          pure (FGrouped inner al cols)
    else do
      jt <- is "json_table"
      po <- ahead 1 "("
      if jt && po
        then FJsonTable <$> jsonTable
        else do
          tbl <- qualifiedName
          fp <- take' "("
          if fp
            then do
              when (length tbl /= 1) $ syntax "table-function name must be unqualified"
              star <- take' "*"
              args <- if star then expect ")" >> pure [] else do
                e <- take' ")"
                if e then pure [] else functionArgs False <* expect ")"
              asKw <- take' "as"
              po2 <- is "("
              alias <-
                if not asKw || not po2
                  then if asKw then Just <$> identifier else sourceAlias
                  else pure Nothing
              (cols, defs) <- do
                o <- take' "("
                if not o
                  then pure ([], [])
                  else do
                    c <- identifier
                    typed <- not <$> isAny [",", ")"]
                    when (not typed && isNothing alias) $ syntax "column aliases require a relation alias"
                    let loop cs ds col = do
                          (cs', ds') <-
                            if typed
                              then do
                                ty <- typeName
                                pure (cs, ColumnDef col ty [] Nothing Nothing Nothing : ds)
                              else pure (col : cs, ds)
                          more <- take' ","
                          if more then identifier >>= loop cs' ds' else pure (reverse cs', reverse ds')
                    r <- loop [] [] c
                    expect ")"
                    pure r
              pure (FFunction (FuncCall (head tbl) args False star [] Nothing False) alias cols defs lateral)
            else do
              when lateral $ syntax "LATERAL requires a query or table function"
              nameEnd <- getAt
              al <- sourceAlias
              aliasEnd <- getAt
              cols <- if isJust al then optionalNames else pure []
              listEnd <- getAt
              ctes <- P $ \st -> Right (psCtes st, st)
              depthHere <- getDepth
              let sp = FromSpan tbl (nameEnd - 1) aliasEnd al (if listEnd > aliasEnd then Just (aliasEnd, listEnd - 1) else Nothing) cols (length tbl == 1 && head tbl `elem` ctes) depthHere
              P $ \st -> Right ((), st {psSpans = sp : psSpans st})
              pure (FTable tbl al cols)

functionArgs :: Bool -> P [Expr]
functionArgs _ = go []
  where
    go acc = do
      bad <- isAny ["*", "distinct", "all"]
      when bad $ syntax "invalid table-function argument"
      t <- peek
      arrow <- ahead 1 "=>"
      arg <-
        if isNameTok t && arrow
          then do
            n <- identifier
            expect "=>"
            when (any (isNamed n) acc) $ syntax "duplicate argument name"
            NamedArg n <$> expression 0
          else do
            when (any isNamedArg acc) $ syntax "positional argument follows named argument"
            expression 0
      more <- take' ","
      if more then go (arg : acc) else pure (reverse (arg : acc))
    isNamed n (NamedArg m _) = n == m
    isNamed _ _ = False

isNamedArg :: Expr -> Bool
isNamedArg (NamedArg _ _) = True
isNamedArg _ = False

-- | Expression-position subquery disambiguation (grammar.md §25).
expressionQueryStart :: P Bool
expressionQueryStart = do
  qs <- queryStart
  p <- is "("
  if not qs
    then pure False
    else
      if not p
        then pure True
        else do
          a <- getAt
          scanParens a (\nxt -> any (`tokIs` nxt) [")", "union", "intersect", "except", "order", "limit", "offset"])

sourceQueryStart :: P Bool
sourceQueryStart = do
  qs <- queryStart
  p <- is "("
  if not qs
    then pure False
    else
      if not p
        then pure True
        else do
          a <- getAt
          scanParens a (\nxt -> tKind nxt == TEnd || not (any (`tokIs` nxt) ["as", "join", "inner", "left", "right", "full", "cross", "natural"]))

scanParens :: Int -> (Token -> Bool) -> P Bool
scanParens start decide = go start (0 :: Int)
  where
    go i n = do
      t <- tokAt i
      if
        | tKind t == TEnd -> pure True
        | tokIs "(" t -> go (i + 1) (n + 1)
        | tokIs ")" t ->
            if n - 1 == 0
              then decide <$> tokAt (i + 1)
              else go (i + 1) (n - 1)
        | otherwise -> go (i + 1) n

sourceAlias :: P (Maybe Name)
sourceAlias = do
  a <- take' "as"
  if a
    then Just <$> identifier
    else do
      t <- peek
      if tKind t == TName || (tKind t == TWord && not (clauseWord (tText t)))
        then Just <$> identifier
        else pure Nothing

-- CREATE ----------------------------------------------------------------------------------------

create :: P Statement
create = do
  replace <- take' "or"
  when replace (expect "replace")
  temporary <- do
    a <- take' "temporary"
    if a then pure True else take' "temp"
  u <- take' "unlogged"
  when u $ failP (featureNotSupported "unlogged tables are not supported")
  m <- take' "materialized"
  when m $ do
    when temporary $ syntax "syntax error at or near \"MATERIALIZED\""
    when replace $ syntax "syntax error at or near \"MATERIALIZED\""
    expect "view"
  if m then createMatview else do
    recursive <- take' "recursive"
    v <- take' "view"
    if v
      then createView temporary replace recursive
      else do
        when recursive $ syntax "expected VIEW after RECURSIVE"
        when replace $ syntax "expected VIEW after OR REPLACE"
        t <- take' "table"
        if t
          then createTable temporary
          else do
            when temporary $ syntax "expected TABLE after TEMP"
            dom <- take' "domain"
            s <- if dom then pure False else take' "sequence"
            if dom then createDomain else if s
              then do
                ine <- ifNotExists
                n <- qualifiedName
                SCreateSequence n ine <$> sequenceOptions False
              else do
                ty <- take' "type"
                if ty
                  then do
                    n <- qualifiedName
                    expect "as"
                    en <- take' "enum"
                    expect "("
                    e <- take' ")"
                    if en
                      then do
                        ls <- if e then pure [] else sepBy1 stringToken <* expect ")"
                        pure (SCreateEnum n ls)
                      else do
                        fs <- if e then pure [] else sepBy1 column <* expect ")"
                        pure (SCreateType n fs)
                  else do
                    unique <- take' "unique"
                    i <- take' "index"
                    if i then createIndex unique else syntax "syntax error at or near CREATE object kind"

-- | CREATE MATERIALIZED VIEW (materialized-views.md §1).
createMatview :: P Statement
createMatview = do
  ine <- ifNotExists
  n <- qualifiedName
  cols <- optionalNames
  w <- isAny ["with", "using", "tablespace"]
  when w $ syntax "syntax error: storage parameters, access methods and tablespaces are not supported"
  expect "as"
  start <- getAt
  q <- nested query
  end <- getAt
  def <- sliceText start end
  wd <- do
    wt <- take' "with"
    if wt
      then do
        no <- take' "no"
        expect "data"
        pure (not no)
      else pure True
  pure (SCreateMatview n ine cols q def wd)

createView :: Bool -> Bool -> Bool -> P Statement
createView temporary replace recursive = do
  ine <- ifNotExists
  when (replace && ine) $ syntax "OR REPLACE and IF NOT EXISTS cannot be combined"
  n <- qualifiedName
  cols <- optionalNames
  opts <- do
    w <- take' "with"
    if not w
      then pure []
      else do
        expect "("
        os <- sepBy1 $ do
          o <- identifier
          eq <- take' "="
          val <-
            if eq
              then do
                t <- advance
                when (tKind t == TEnd || tKind t == TSym) $ syntax "expected view option value"
                pure (tText t)
              else pure "true"
          pure (o, val)
        expect ")"
        pure os
  expect "as"
  start <- getAt
  q <- nested query
  end <- getAt
  def0 <- sliceText start end
  chk <- do
    w <- take' "with"
    if not w
      then pure 0
      else do
        l <- take' "local"
        unless l (() <$ take' "cascaded")
        expect "check"
        expect "option"
        pure (if l then 1 else 2)
  if recursive
    then do
      when (null cols) $ syntax "recursive view requires a column list"
      when (chk /= 0 || any ((== "check_option") . fst) opts) $ failP (featureNotSupported "CHECK OPTION is not supported on recursive views")
      let quoteN x = "\"" ++ concatMap (\c -> if c == '"' then "\"\"" else [c]) x ++ "\""
          qn = quoteN (last n)
          qc = foldr1 (\a b -> a ++ " , " ++ b) (map quoteN cols)
          def1 = "with recursive " ++ qn ++ " ( " ++ qc ++ " ) as ( " ++ def0 ++ " ) select " ++ qc ++ " from " ++ qn
      q' <- either failP pure (parseStatement def1)
      pure (SCreateView n temporary replace ine cols q' def1 chk opts)
    else pure (SCreateView n temporary replace ine cols q def0 chk opts)

sequenceOptions :: Bool -> P [SeqOption]
sequenceOptions alter' = go S.empty []
  where
    go seen acc = do
      r <- one
      case r of
        Nothing -> pure (reverse acc)
        Just o -> do
          when (S.member (soName o) seen) $ syntax "conflicting or redundant options"
          go (S.insert (soName o) seen) (o : acc)
    one = do
      t <- peek
      if
        | tokIs "as" t -> do
            _ <- advance
            when alter' $ failP (featureNotSupported "ALTER SEQUENCE ... AS is not supported")
            ty <- typeName
            pure (Just (SeqOption "as" Nothing (Just ty)))
        | tokIs "increment" t -> advance >> take' "by" >> (Just . opt "increment" <$> sequenceInteger)
        | tokIs "start" t -> advance >> take' "with" >> (Just . opt "start" <$> sequenceInteger)
        | tokIs "restart" t -> do
            _ <- advance
            unless alter' $ syntax "RESTART requires ALTER SEQUENCE"
            w <- take' "with"
            sgn <- isAny ["-", "+"]
            n <- peek
            if w || sgn || tKind n == TInteger
              then Just . opt "restart" <$> sequenceInteger
              else pure (Just (SeqOption "restart" Nothing Nothing))
        | tokIs "minvalue" t -> advance >> (Just . opt "minimum" <$> sequenceInteger)
        | tokIs "maxvalue" t -> advance >> (Just . opt "maximum" <$> sequenceInteger)
        | tokIs "cache" t -> advance >> (Just . opt "cache" <$> sequenceInteger)
        | tokIs "cycle" t -> advance >> pure (Just (opt "cycle" 1))
        | tokIs "no" t -> do
            _ <- advance
            c <- take' "cycle"
            if c
              then pure (Just (opt "cycle" 0))
              else do
                mn <- take' "minvalue"
                if mn
                  then pure (Just (SeqOption "minimum" Nothing Nothing))
                  else expect "maxvalue" >> pure (Just (SeqOption "maximum" Nothing Nothing))
        | tokIs "owned" t -> failP (featureNotSupported "manual sequence ownership is not supported")
        | otherwise -> pure Nothing
    opt n v = SeqOption n (Just v) Nothing

sequenceInteger :: P Integer
sequenceInteger = do
  neg <- take' "-"
  unless neg (() <$ take' "+")
  t <- advance
  unless (tKind t == TInteger) $ syntax "expected integer sequence option"
  let v = read (tText t) :: Integer
      r = if neg then negate v else v
  when (r < -9223372036854775808 || r > 9223372036854775807) $ failP (overflow "sequence option out of range")
  pure r

ifNotExists :: P Bool
ifNotExists = do
  i <- is "if"
  n <- ahead 1 "not"
  if i && n then advance >> advance >> expect "exists" >> pure True else pure False

ifExists :: P Bool
ifExists = do
  i <- is "if"
  e <- ahead 1 "exists"
  if i && e then advance >> advance >> pure True else pure False

createTable :: Bool -> P Statement
createTable temporary = do
  ine <- ifNotExists
  tbl <- qualifiedName
  nameList <- do
    p <- is "("
    if not p
      then pure False
      else do
        a <- getAt
        r <- attempt (advance >> names >> expect ")" >> isAny ["as", "on"])
        setAt a
        pure (r == Just True)
  (cols, cons, colNames) <-
    if nameList
      then do
        ns <- optionalNames
        pure ([], [], ns)
      else do
        p <- take' "("
        if not p
          then pure ([], [], [])
          else do
            els <- sepBy1 $ do
              tc <- tableConstraintStart
              if tc then Right <$> constraint Nothing else Left <$> column
            expect ")"
            pure ([c | Left c <- els], [c | Right c <- els], [])
  oc <- onCommit
  a <- take' "as"
  if a
    then do
      qs <- queryStart
      unless qs $ syntax "expected query after AS"
      q <- subquery
      w <- take' "with"
      wd <-
        if w
          then do
            no <- take' "no"
            expect "data"
            pure (not no)
          else pure True
      pure (SCreateTable tbl temporary ine cols cons (Just q) colNames oc wd)
    else do
      when (null cols && null cons && not nameList) $ do
        -- CREATE TABLE t () is allowed by PostgreSQL; an empty element list stays a table
        pure ()
      pure (SCreateTable tbl temporary ine cols cons Nothing colNames oc True)

onCommit :: P (Maybe String)
onCommit = do
  o <- is "on"
  c <- ahead 1 "commit"
  if not (o && c)
    then pure Nothing
    else do
      _ <- advance
      _ <- advance
      d <- take' "drop"
      if d
        then pure (Just "drop")
        else do
          dl <- take' "delete"
          if dl
            then expect "rows" >> pure (Just "delete")
            else expect "preserve" >> expect "rows" >> pure (Just "preserve")

tableConstraintStart :: P Bool
tableConstraintStart = do
  t <- peek
  a2 <- mapM (ahead 2) ["check", "unique", "foreign", "primary", "exclude"]
  k1 <- ahead 1 "key"
  p1 <- ahead 1 "("
  pure $
    tokIs "exclude" t
      || (tokIs "constraint" t && or a2)
      || (tokIs "primary" t && k1)
      || ((tokIs "check" t || tokIs "unique" t) && p1)
      || (tokIs "foreign" t && k1)

column :: P ColumnDef
column = do
  n <- identifier
  ty <- typeName
  coll <- do
    c <- take' "collate"
    if c then Just <$> identifier else pure Nothing
  let loop cons ident gen = do
        more <- isAny ["generated", "constraint", "primary", "not", "null", "default", "check", "unique", "references"]
        if not more
          then pure (reverse cons, ident, gen)
          else do
            g <- take' "generated"
            if g
              then do
                -- identity, or a stored generated column
                al <- is "always"
                as' <- ahead 1 "as"
                pr <- ahead 2 "("
                if al && as' && pr
                  then do
                    _ <- advance
                    _ <- advance
                    expect "("
                    e <- storedExpression
                    expect ")"
                    st <- do
                      s <- take' "stored"
                      if s
                        then pure (Just True)
                        else do
                          v <- take' "virtual"
                          pure (if v then Just False else Nothing)
                    when (isJust gen || isJust ident) $ syntax "multiple generation clauses specified"
                    loop cons ident (Just (Generated e st))
                  else do
                    by <- is "by"
                    d <- ahead 1 "default"
                    a2 <- ahead 2 "as"
                    p3 <- ahead 3 "("
                    when (by && d && a2 && p3) $ syntax "for a generated column, GENERATED ALWAYS must be specified"
                    when (isJust ident) $ syntax "multiple identity specifications"
                    when (isJust gen) $ syntax "both identity and generation expression specified"
                    i <- identity
                    loop cons (Just i) gen
              else do
                c <- constraint (Just n)
                loop (c : cons) ident gen
  (cons, ident, gen) <- loop [] Nothing Nothing
  pure (ColumnDef n ty cons ident coll gen)

identity :: P Identity
identity = do
  always <- take' "always"
  unless always (expect "by" >> expect "default")
  expect "as"
  expect "identity"
  (sname, opts) <- do
    p <- take' "("
    if not p
      then pure (Nothing, [])
      else do
        let loop sn os = do
              c <- is ")"
              if c
                then pure (sn, os)
                else do
                  s <- take' "sequence"
                  if s
                    then do
                      expect "name"
                      when (isJust sn) $ syntax "duplicate SEQUENCE NAME"
                      nm <- identifier
                      loop (Just nm) os
                    else do
                      nxt <- sequenceOptions False
                      when (null nxt) $ syntax "expected identity sequence option"
                      loop sn (os ++ nxt)
        r <- loop Nothing []
        expect ")"
        pure r
  let names' = map soName opts
  when (any (== "as") names' || length names' /= S.size (S.fromList names')) $ syntax "conflicting or redundant options"
  pure (Identity always sname opts)

constraint :: Maybe Name -> P Constraint
constraint col = do
  cn <- do
    c <- take' "constraint"
    if c then Just <$> identifier else pure Nothing
  ex <- take' "exclude"
  if ex
    then do
      when (isJust col) $ syntax "EXCLUDE must be a table constraint"
      method <- do
        u <- take' "using"
        if u then identifier else pure "btree"
      expect "("
      els <- sepBy1 $ do
        e <- storedExpression
        expect "with"
        op <- tText <$> advance
        unless (op `elem` ["&&", "=", "<>", "<", ">", "<=", ">=", "@>", "<@", "<<", ">>", "&<", "&>", "-|-"]) $ syntax "expected exclusion operator"
        pure (e, op)
      expect ")"
      predicate <- do
        w <- take' "where"
        if w then Just <$> (expect "(" *> storedExpression <* expect ")") else pure Nothing
      pure (emptyConstraint "exclude") {conName = cn, conExpr = predicate, conMethod = Just method, conExclude = els}
    else do
      let colList = maybe [] pure col
      t <- peek
      base <-
        if
          | tokIs "primary" t -> do
              _ <- advance
              expect "key"
              cs <- if isNothing col then expect "(" *> names <* expect ")" else pure colList
              pure (emptyConstraint "primary_key") {conColumns = cs}
          | tokIs "unique" t -> do
              _ <- advance
              cs <- if isNothing col then expect "(" *> names <* expect ")" else pure colList
              pure (emptyConstraint "unique") {conColumns = cs}
          | tokIs "not" t -> advance >> expect "null" >> pure (emptyConstraint "not_null") {conColumns = colList}
          | tokIs "null" t -> advance >> pure (emptyConstraint "null") {conColumns = colList}
          | tokIs "default" t -> do
              _ <- advance
              e <- storedExpression
              pure (emptyConstraint "default") {conColumns = colList, conExpr = Just e}
          | tokIs "check" t -> do
              _ <- advance
              expect "("
              e <- storedExpression
              expect ")"
              pure (emptyConstraint "check") {conColumns = colList, conExpr = Just e}
          | tokIs "foreign" t -> do
              _ <- advance
              expect "key"
              expect "("
              cs <- names
              expect ")"
              pure (emptyConstraint "foreign_key") {conColumns = cs}
          | tokIs "references" t && isJust col -> pure (emptyConstraint "foreign_key") {conColumns = colList}
          | otherwise -> syntax "syntax error at or near constraint"
      c <-
        if conKind base == "foreign_key"
          then do
            expect "references"
            ref <- qualifiedName
            rcols <- optionalNames
            mf <- do
              m <- take' "match"
              if not m
                then pure False
                else do
                  f <- take' "full"
                  if f
                    then pure True
                    else do
                      s <- take' "simple"
                      unless s $ expect "partial" >> failP (featureNotSupported "MATCH PARTIAL not yet implemented")
                      pure False
            let loop od ou ds us = do
                  o <- take' "on"
                  if not o
                    then pure (od, ou)
                    else do
                      d <- take' "delete"
                      if d
                        then do
                          when ds $ syntax "conflicting ON DELETE"
                          a <- referenceAction
                          loop a ou True us
                        else do
                          expect "update"
                          when us $ syntax "conflicting ON UPDATE"
                          a <- referenceAction
                          loop od a ds True
            (od, ou) <- loop "no_action" "no_action" False False
            pure base {conReference = Just ref, conRefColumns = rcols, conMatchFull = mf, conOnDelete = od, conOnUpdate = ou}
          else pure base
      when (isNothing col && conKind c `elem` ["default", "null", "not_null"]) $ syntax "column constraint outside column"
      pure c {conName = cn}

referenceAction :: P String
referenceAction = do
  c <- take' "cascade"
  if c
    then pure "cascade"
    else do
      r <- take' "restrict"
      if r
        then pure "restrict"
        else do
          n <- take' "no"
          if n
            then expect "action" >> pure "no_action"
            else do
              expect "set"
              nl <- take' "null"
              if nl then pure "set_null" else expect "default" >> pure "set_default"

-- | CREATE DOMAIN name [AS] base [COLLATE c] [DEFAULT e] [[CONSTRAINT n] NOT NULL | NULL | CHECK (e)]…
createDomain :: P Statement
createDomain = do
  n <- qualifiedName
  _ <- take' "as"
  ty <- typeName
  let loop colls cons = do
        t <- peek
        if
          | tokIs "collate" t -> advance >> identifier >>= \c -> loop (colls ++ [Just c]) cons
          | tokIs "default" t -> do
              _ <- advance
              e <- storedExpression
              loop colls (cons ++ [(emptyConstraint "default") {conExpr = Just e}])
          | tokIs "constraint" t -> do
              _ <- advance
              cn <- identifier
              c <- one
              loop colls (cons ++ [c {conName = Just cn}])
          | tokIs "not" t || tokIs "null" t || tokIs "check" t -> one >>= \c -> loop colls (cons ++ [c])
          | otherwise -> pure (colls, cons)
      one = do
        t <- peek
        if
          | tokIs "not" t -> advance >> expect "null" >> pure (emptyConstraint "not_null")
          | tokIs "null" t -> advance >> pure (emptyConstraint "null")
          | tokIs "check" t -> do
              _ <- advance
              expect "("
              e <- storedExpression
              expect ")"
              nv <- isAny ["not"]
              when nv $ do
                v <- ahead 1 "valid"
                when v $ syntax "syntax error at or near \"VALID\""
              pure (emptyConstraint "check") {conExpr = Just e}
          | otherwise -> syntax ("syntax error at or near \"" ++ tText t ++ "\"")
  (colls, cons) <- loop [] []
  pure (SCreateDomain n ty colls cons)

-- | ALTER DOMAIN name action (domain.md §5).
alterDomain :: P Statement
alterDomain = do
  n <- qualifiedName
  t <- peek
  act <-
    if
      | tokIs "add" t -> do
          _ <- advance
          cn <- do
            c <- take' "constraint"
            if c then Just <$> identifier else pure Nothing
          k <- peek
          if
            | tokIs "check" k -> do
                _ <- advance
                expect "("
                e <- storedExpression
                expect ")"
                nv <- notValid
                pure (DaAddCheck cn e nv)
            | tokIs "not" k -> advance >> expect "null" >> notValid >>= \nv -> pure (DaAddNotNull cn nv)
            | otherwise -> syntax ("syntax error at or near \"" ++ tText k ++ "\"")
      | tokIs "validate" t -> advance >> expect "constraint" >> DaValidate <$> identifier
      | tokIs "drop" t -> do
          _ <- advance
          k <- peek
          if
            | tokIs "constraint" k -> do
                _ <- advance
                ie <- ifExists
                cn <- identifier
                c <- take' "cascade"
                unless c (() <$ take' "restrict")
                pure (DaDropConstraint ie cn)
            | tokIs "default" k -> advance >> pure DaDropDefault
            | tokIs "not" k -> advance >> expect "null" >> pure DaDropNotNull
            | otherwise -> failP (featureNotSupported "this ALTER DOMAIN form is not supported")
      | tokIs "set" t -> do
          _ <- advance
          k <- peek
          if
            | tokIs "default" k -> advance >> DaSetDefault <$> storedExpression
            | tokIs "not" k -> advance >> expect "null" >> pure DaSetNotNull
            | otherwise -> failP (featureNotSupported "this ALTER DOMAIN form is not supported")
      | tokIs "rename" t -> do
          _ <- advance
          c <- take' "constraint"
          if c
            then do
              a <- identifier
              expect "to"
              DaRenameConstraint a <$> identifier
            else expect "to" >> DaRename <$> identifier
      | otherwise -> failP (featureNotSupported "this ALTER DOMAIN form is not supported")
  pure (SAlterDomain n act)
  where
    notValid = do
      nv <- take' "not"
      when nv (expect "valid")
      pure nv

drop' :: P Statement
drop' = do
  t <- peek
  kind <-
    if
      | tokIs "domain" t -> advance >> pure "domain"
      | tokIs "sequence" t -> advance >> pure "sequence"
      | tokIs "type" t -> advance >> pure "type"
      | tokIs "table" t -> advance >> pure "table"
      | tokIs "view" t -> advance >> pure "view"
      | tokIs "materialized" t -> advance >> expect "view" >> pure "matview"
      | tokIs "index" t -> advance >> pure "index"
      | otherwise -> failP (featureNotSupported "DROP object kind is not implemented")
  ie <- ifExists
  ns <- sepBy1 qualifiedName
  cascade <- take' "cascade"
  unless cascade (() <$ take' "restrict")
  pure $ case kind of
    "sequence" -> SDropSequence ns ie cascade
    "type" -> SDropType ns ie cascade
    "domain" -> SDropDomain ns ie cascade
    "table" -> SDropTable ns ie cascade
    "view" -> SDropView ns ie cascade
    "matview" -> SDropMatview ns ie cascade
    _ -> SDropIndex ns ie cascade

-- DML -------------------------------------------------------------------------------------------

insert :: P Statement
insert = do
  expect "into"
  tbl <- qualifiedName
  alias <- do
    a <- take' "as"
    if a then Just <$> identifier else pure Nothing
  cols <- do
    qs <- queryStart
    p <- is "("
    if qs && p
      then do
        a <- getAt
        r <- attempt optionalNames
        case r of
          Just ns -> pure ns
          Nothing -> setAt a >> pure []
      else optionalNames
  overriding <- do
    o <- take' "overriding"
    if not o
      then pure Nothing
      else do
        s <- take' "system"
        unless s (expect "user")
        expect "value"
        pure (Just (if s then "system" else "user"))
  dflt <- take' "default"
  (rows, q, defaults) <-
    if dflt
      then expect "values" >> pure ([], Nothing, True)
      else do
        qs <- queryStart
        unless qs $ syntax "syntax error: expected VALUES, DEFAULT VALUES, or SELECT"
        q <- readQuery
        case q of
          SValues rs [] Nothing Nothing -> pure (rs, Nothing, False)
          _ -> pure ([], Just q, False)
  conflict <- do
    o <- take' "on"
    if not o
      then pure Nothing
      else do
        expect "conflict"
        (els, cons, predicate) <- do
          p <- take' "("
          if p
            then do
              es <- sepBy1 $ do
                -- an element is spelled like a CREATE INDEX key: a column, a bare call, or a
                -- parenthesized expression (upsert.md §2)
                c <- exprBody 81 False
                coll <- do
                  cl <- take' "collate"
                  if cl then Just <$> identifier else pure Nothing
                t <- peek
                ord' <- isAny ["asc", "desc", "nulls"]
                opc <- if isNameTok t && not ord' then Just <$> identifier else pure Nothing
                a <- take' "asc"
                d <- if a then pure True else take' "desc"
                n <- take' "nulls"
                when n $ do
                  f <- take' "first"
                  unless f (expect "last")
                pure (c, coll, opc, d || n)
              expect ")"
              w <- take' "where"
              pr <- if w then Just <$> expression 0 else pure Nothing
              pure (es, Nothing, pr)
            else do
              on <- take' "on"
              if on
                then do
                  expect "constraint"
                  n <- identifier
                  pure ([], Just n, Nothing)
                else pure ([], Nothing, Nothing)
        expect "do"
        nothing <- take' "nothing"
        (as', wh) <-
          if nothing
            then pure ([], Nothing)
            else do
              expect "update"
              expect "set"
              as' <- assignments
              w <- take' "where"
              wh <- if w then Just <$> expression 0 else pure Nothing
              pure (as', wh)
        pure (Just (Conflict els cons predicate nothing as' wh))
  ret <- returning
  pure (SInsert tbl cols rows q defaults ret overriding alias conflict)

assignments :: P [(Name, Expr)]
assignments = sepBy1 $ do
  c <- identifier
  expect "="
  e <- expression 0
  pure (c, e)

returning :: P (Maybe Returning)
returning = do
  r <- take' "returning"
  if not r
    then pure Nothing
    else do
      w <- is "with"
      p <- ahead 1 "("
      on2 <- (||) <$> ahead 2 "old" <*> ahead 2 "new"
      a3 <- ahead 3 "as"
      (o, n) <-
        if w && p && on2 && a3
          then do
            _ <- advance
            expect "("
            let loop (o, n, so, sn) = do
                  old <- take' "old"
                  unless old (expect "new")
                  expect "as"
                  al <- identifier
                  st <-
                    if old
                      then do
                        when so $ syntax "OLD cannot be specified multiple times"
                        pure (al, n, True, sn)
                      else do
                        when sn $ syntax "NEW cannot be specified multiple times"
                        pure (o, al, so, True)
                  more <- take' ","
                  if more then loop st else pure st
            (o, n, _, _) <- loop ("old", "new", False, False)
            expect ")"
            pure (o, n)
          else pure ("old", "new")
      is' <- items
      pure (Just (Returning is' o n))

update :: P Statement
update = do
  tbl <- qualifiedName
  al <- sourceAlias
  expect "set"
  as' <- assignments
  from <- do
    f <- take' "from"
    if f then fromList else pure []
  wh <- optionalClause "where" (expression 0)
  ret <- returning
  pure (SUpdate tbl al as' from wh ret)

delete :: P Statement
delete = do
  expect "from"
  tbl <- qualifiedName
  al <- sourceAlias
  using <- do
    u <- take' "using"
    if u then fromList else pure []
  wh <- optionalClause "where" (expression 0)
  ret <- returning
  pure (SDelete tbl al using wh ret)

merge :: P Statement
merge = do
  expect "into"
  tbl <- qualifiedName
  al <- sourceAlias
  expect "using"
  src <- joined
  expect "on"
  on <- expression 0
  let loop acc closed = do
        w <- take' "when"
        if not w
          then pure (reverse acc)
          else do
            unmatched <- take' "not"
            expect "matched"
            kind <-
              if unmatched
                then do
                  b <- take' "by"
                  if b
                    then do
                      s <- take' "source"
                      if s then pure "source" else expect "target" >> pure "target"
                    else pure "target"
                else pure "matched"
            when (S.member kind closed) $ syntax "unreachable WHEN clause specified after unconditional WHEN clause"
            a <- take' "and"
            cond <- if a then Just <$> expression 0 else pure Nothing
            expect "then"
            let closed' = if isNothing cond then S.insert kind closed else closed
            d <- take' "do"
            mw <-
              if d
                then expect "nothing" >> pure (MergeWhen kind cond "nothing" [] [] [] False Nothing)
                else do
                  t <- peek
                  if
                    | kind /= "target" && tokIs "delete" t -> advance >> pure (MergeWhen kind cond "delete" [] [] [] False Nothing)
                    | kind /= "target" && tokIs "update" t -> do
                        _ <- advance
                        expect "set"
                        as' <- assignments
                        pure (MergeWhen kind cond "update" as' [] [] False Nothing)
                    | kind == "target" && tokIs "insert" t -> do
                        _ <- advance
                        cols <- optionalNames
                        ov <- do
                          o <- take' "overriding"
                          if not o
                            then pure Nothing
                            else do
                              s <- take' "system"
                              unless s (expect "user")
                              expect "value"
                              pure (Just (if s then "system" else "user"))
                        df <- take' "default"
                        if df
                          then expect "values" >> pure (MergeWhen kind cond "insert" [] cols [] True ov)
                          else do
                            expect "values"
                            expect "("
                            e <- is ")"
                            vs <- if e then pure [] else expressionList
                            expect ")"
                            pure (MergeWhen kind cond "insert" [] cols vs False ov)
                    | otherwise -> syntax "syntax error in MERGE action"
            loop (mw : acc) closed'
  whens <- loop [] S.empty
  when (null whens) $ syntax "syntax error: MERGE requires a WHEN clause"
  ret <- returning
  pure (SMerge tbl al src on whens ret)

reindex :: P Statement
reindex = do
  conc0 <- do
    p <- take' "("
    if not p
      then pure False
      else do
        let loop c = do
              opt <- identifier
              when (opt == "tablespace") $ identifier >> failP (featureNotSupported "tablespaces are not supported")
              unless (opt `elem` ["verbose", "concurrently"]) $ syntax ("unrecognized REINDEX option \"" ++ opt ++ "\"")
              stop <- isAny [",", ")"]
              v <-
                if stop
                  then pure True
                  else do
                    w <- map toLower . tText <$> advance
                    case w of
                      _ | w `elem` ["true", "on", "1"] -> pure True
                      _ | w `elem` ["false", "off", "0"] -> pure False
                      _ -> syntax "REINDEX option requires a Boolean value"
              let c' = if opt == "concurrently" then v else c
              more <- take' ","
              if more then loop c' else pure c'
        r <- loop False
        expect ")"
        pure r
  target <- identifier
  unless (target `elem` ["index", "table", "database", "system", "schema"]) $ syntax "syntax error at REINDEX target"
  let relation = target `elem` ["index", "table"]
  cc <- is "concurrently"
  a <- getAt
  nt <- tokAt (a + 1)
  conc <-
    if cc && (not relation || (tKind nt /= TEnd && not (tokIs ";" nt)))
      then advance >> pure True
      else pure conc0
  t <- peek
  n <-
    if relation || target == "schema"
      then Just <$> qualifiedName
      else
        if tKind t == TEnd || tokIs ";" t
          then pure Nothing
          else Just <$> qualifiedName
  pure (SReindex target n conc)

createIndex :: Bool -> P Statement
createIndex unique = do
  ine <- ifNotExists
  on <- is "on"
  on1 <- ahead 1 "on"
  p2 <- ahead 2 "("
  nm <- if on && (not on1 || p2) then pure Nothing else Just <$> qualifiedName
  when (ine && isNothing nm) $ syntax "syntax error: IF NOT EXISTS requires an index name"
  expect "on"
  tbl <- qualifiedName
  method <- do
    u <- take' "using"
    if u then identifier else pure "btree"
  expect "("
  keys <- sepBy1 $ do
    start <- getAt
    st <- tokAt start
    e <- expression 0
    end <- getAt
    case e of
      ColName _ -> pure ()
      Call _ -> pure ()
      _ -> unless (tokIs "(" st) $ syntax "syntax error: index expression must be parenthesized"
    -- the parentheses around an expression key are syntax, not part of its stored text
    toks <- mapM tokAt [start .. end - 1]
    let depths = scanl (\d t -> if tokIs "(" t then d + 1 else if tokIs ")" t then d - 1 else d) (0 :: Int) toks
        -- the opening parenthesis closes only at the last token: it wraps the whole key
        wrapped = length toks >= 2 && tokIs "(" (head toks) && tokIs ")" (last toks) && all (> 0) (init (drop 1 depths))
    txt <- if wrapped then sliceText (start + 1) (end - 1) else sliceText start end
    t <- peek
    ordWord <- isAny ["asc", "desc", "nulls"]
    opc <- if isNameTok t && not ordWord then Just <$> identifier else pure Nothing
    explicitDir <- isAny ["desc", "asc"]
    d <- take' "desc"
    unless d (() <$ take' "asc")
    nf <- nullsClause
    pure (IndexKeyDef (Stored txt e) d nf opc explicitDir)
  expect ")"
  wh <- do
    w <- take' "where"
    if w then Just <$> storedExpression else pure Nothing
  pure (SCreateIndex nm tbl unique ine method keys wh)

alter :: P Statement
alter = do
  ty <- take' "type"
  dm <- if ty then pure False else take' "domain"
  if ty then alterType else if dm then alterDomain else alter'

-- | ALTER TYPE name ADD VALUE [IF NOT EXISTS] 'new' [BEFORE | AFTER 'existing'] (enum.md §1.1); every
-- other ALTER TYPE form is 0A000.
alterType :: P Statement
alterType = do
  n <- qualifiedName
  a <- take' "add"
  v <- if a then take' "value" else pure False
  unless (a && v) $ failP (featureNotSupported "this ALTER TYPE form is not supported")
  ine <- do
    i <- take' "if"
    when i (expect "not" >> expect "exists")
    pure i
  new <- stringToken
  b <- take' "before"
  af <- if b then pure False else take' "after"
  pos <- if b || af then (\x -> Just (b, x)) <$> stringToken else pure Nothing
  pure (SAlterTypeAddValue n ine new pos)

stringToken :: P String
stringToken = do
  t <- peek
  unless (tKind t == TString) $ syntax ("syntax error at or near \"" ++ tText t ++ "\"")
  _ <- advance
  pure (tText t)

alter' :: P Statement
alter' = do
  s <- take' "sequence"
  if s
    then do
      ie <- ifExists
      n <- qualifiedName
      r <- take' "rename"
      if r
        then do
          expect "to"
          nn <- identifier
          pure (SAlterSequence n ie (Just nn) [])
        else do
          opts <- sequenceOptions True
          when (null opts) $ syntax "syntax error: expected sequence options"
          pure (SAlterSequence n ie Nothing opts)
    else do
     mat <- take' "materialized"
     if mat
      then do
        expect "view"
        ie <- ifExists
        tbl <- qualifiedName
        rn <- is "rename"
        -- the other PostgreSQL actions change objects jed does not have (materialized-views.md §9)
        unless rn $ failP (featureNotSupported "this ALTER MATERIALIZED VIEW action is not supported")
        acts <- sepBy1 (alterItem False (pure ()))
        pure (SAlterMatview tbl ie (concat acts))
      else do
      view <- take' "view"
      unless view (expect "table")
      ie <- ifExists
      tbl <- qualifiedName
      let owner = do
            o <- take' "owner"
            when o $ expect "to" >> identifier >> failP (featureNotSupported "ALTER VIEW OWNER TO is not supported")
      when view owner
      acts <- sepBy1 (alterItem view owner)
      pure (SAlterTable tbl ie (concat acts) view)

alterItem :: Bool -> P () -> P [AlterAction]
alterItem view owner = do
  when view owner
  sr <- isAny ["set", "reset"]
  if view && sr
    then do
      reset <- take' "reset"
      unless reset (expect "set")
      sch <- if reset then pure False else take' "schema"
      when sch $ identifier >> failP (featureNotSupported "ALTER VIEW SET SCHEMA is not supported")
      expect "("
      let loop seen acc = do
            o <- identifier
            when (S.member o seen) $ failP (sqlError "22023" "view option specified more than once")
            eq <- if reset then pure False else take' "="
            v <-
              if eq
                then do
                  sgn <- do
                    m <- take' "-"
                    if m then pure "-" else do
                      p <- take' "+"
                      pure (if p then "+" else "")
                  t <- advance
                  when (tKind t == TEnd || tKind t == TSym) $ syntax "expected option value"
                  pure (sgn ++ tText t)
                else pure "true"
            let a = (alterAction (if reset then "reset_option" else "set_option")) {aaName = Just o, aaNewName = Just v}
            more <- take' ","
            if more then loop (S.insert o seen) (a : acc) else pure (reverse (a : acc))
      r <- loop S.empty []
      expect ")"
      pure r
    else do
      t <- peek
      if
        | tokIs "add" t -> do
            _ <- advance
            _ <- take' "column"
            tc <- tableConstraintStart
            if tc
              then do
                c <- constraint Nothing
                pure [(alterAction "add_constraint") {aaConstraint = Just c}]
              else do
                ine <- ifNotExists
                c <- column
                pure [(alterAction "add_column") {aaColumn = Just c, aaIfExists = ine}]
        | tokIs "drop" t -> do
            _ <- advance
            pk <- take' "primary"
            if pk
              then do
                expect "key"
                c <- take' "cascade"
                unless c (() <$ take' "restrict")
                pure [alterAction (if c then "drop_primary_key_cascade" else "drop_primary_key")]
              else do
                con <- take' "constraint"
                unless con (() <$ take' "column")
                ie <- ifExists
                n <- identifier
                c <- take' "cascade"
                unless c (() <$ take' "restrict")
                let a = (if con then "drop_constraint" else "drop_column") ++ (if c then "_cascade" else "")
                pure [(alterAction a) {aaName = Just n, aaIfExists = ie}]
        | tokIs "rename" t -> do
            _ <- advance
            con <- take' "constraint"
            if con
              then do
                n <- identifier
                expect "to"
                nn <- identifier
                pure [(alterAction "rename_constraint") {aaName = Just n, aaNewName = Just nn}]
              else do
                to <- take' "to"
                if to
                  then do
                    nn <- identifier
                    pure [(alterAction "rename_table") {aaNewName = Just nn}]
                  else do
                    _ <- take' "column"
                    n <- identifier
                    expect "to"
                    nn <- identifier
                    pure [(alterAction "rename_column") {aaName = Just n, aaNewName = Just nn}]
        | tokIs "alter" t -> do
            _ <- advance
            _ <- take' "column"
            n <- identifier
            ad <- take' "add"
            if ad
              then do
                expect "generated"
                i <- identity
                pure [(alterAction "add_identity") {aaName = Just n, aaIdentity = Just i}]
              else do
                rs <- is "restart"
                st <- is "set"
                d1 <- ahead 1 "default"
                n1 <- ahead 1 "not"
                da1 <- ahead 1 "data"
                ex1 <- ahead 1 "expression"
                if rs || (st && not d1 && not n1 && not da1 && not ex1)
                  then do
                    let loop opts gen = do
                          more <- isAny ["set", "restart"]
                          if not more
                            then pure (opts, gen)
                            else do
                              s' <- take' "set"
                              if s'
                                then do
                                  g <- take' "generated"
                                  if g
                                    then do
                                      when (isJust gen) $ syntax "conflicting or redundant options"
                                      al <- take' "always"
                                      unless al (expect "by" >> expect "default")
                                      loop opts (Just al)
                                    else do
                                      bad <- isAny ["as", "restart", "sequence"]
                                      when bad $ syntax "syntax error in identity option"
                                      nxt <- sequenceOptions True
                                      when (null nxt) $ syntax "syntax error: expected identity option"
                                      loop (opts ++ nxt) gen
                                else do
                                  nxt <- sequenceOptions True
                                  loop (opts ++ nxt) gen
                    (opts, gen) <- loop [] Nothing
                    let ns = map soName opts
                    when (length ns /= S.size (S.fromList ns)) $ syntax "conflicting or redundant options"
                    pure [(alterAction "set_identity") {aaName = Just n, aaSeqOptions = opts, aaGenerated = gen}]
                  else do
                    s' <- take' "set"
                    if s'
                      then do
                        dflt <- take' "default"
                        if dflt
                          then do
                            e <- storedExpression
                            pure [(alterAction "set_default") {aaName = Just n, aaExpr = Just e}]
                          else do
                            dat <- take' "data"
                            if dat
                              then do
                                expect "type"
                                ty <- typeName
                                u <- take' "using"
                                e <- if u then Just <$> storedExpression else pure Nothing
                                pure [(alterAction "type") {aaName = Just n, aaType = Just ty, aaExpr = e}]
                              else do
                                ex <- take' "expression"
                                if ex
                                  then do
                                    expect "as"
                                    expect "("
                                    e <- storedExpression
                                    expect ")"
                                    pure [(alterAction "set_expression") {aaName = Just n, aaExpr = Just e}]
                                  else do
                                    expect "not"
                                    expect "null"
                                    pure [(alterAction "set_not_null") {aaName = Just n}]
                      else do
                        dr <- take' "drop"
                        if dr
                          then do
                            idn <- take' "identity"
                            if idn
                              then do
                                ie <- ifExists
                                pure [(alterAction "drop_identity") {aaName = Just n, aaIfExists = ie}]
                              else do
                                ex <- take' "expression"
                                if ex
                                  then do
                                    ie <- ifExists
                                    pure [(alterAction "drop_expression") {aaName = Just n, aaIfExists = ie}]
                                  else do
                                    dflt <- take' "default"
                                    if dflt
                                      then pure [(alterAction "drop_default") {aaName = Just n}]
                                      else do
                                        expect "not"
                                        expect "null"
                                        pure [(alterAction "drop_not_null") {aaName = Just n}]
                          else do
                            expect "type"
                            ty <- typeName
                            u <- take' "using"
                            e <- if u then Just <$> storedExpression else pure Nothing
                            pure [(alterAction "type") {aaName = Just n, aaType = Just ty, aaExpr = e}]
        | otherwise -> syntax "syntax error: expected ALTER TABLE action"

-- Expressions -----------------------------------------------------------------------------------

precedenceTable :: M.Map String Int
precedenceTable =
  M.fromList $
    [("or", 10), ("and", 20)]
      ++ [(o, 35) | o <- ["=", "<>", "!=", "<", ">", "<=", ">=", "is", "in", "between", "similar", "like", "ilike", "~", "~*", "!~", "!~*"]]
      ++ [(o, 37) | o <- ["||", "@>", "<@", "&&", "<<", ">>", "<<=", ">>=", "&<", "&>", "-|-", "->", "->>", "#>", "#>>", "?", "?|", "?&", "#-", "@?", "@@"]]
      ++ [("+", 40), ("-", 40), ("*", 50), ("/", 50), ("%", 50), ("^", 52)]

precedenceOf :: Token -> Int
precedenceOf t
  | tKind t == TWord || tKind t == TSym = M.findWithDefault (if isGenericOp t then 37 else -1) (tText t) precedenceTable
  | otherwise = -1

isComparison :: String -> Bool
isComparison o = o `elem` ["=", "<>", "!=", "<", ">", "<=", ">="]

expression :: Int -> P Expr
expression minimum' = expression' minimum' False

expression' :: Int -> Bool -> P Expr
expression' minimum' stopSimilar = nested (exprBody minimum' stopSimilar)

-- | A chain step's operand: the next precedence level down, with no nesting level of its own (the
-- step itself took it).
operand :: Int -> P Expr
operand m = exprBody m False

-- | Precedence climbing with cost.md §7's depth counting: each chained OR / AND / concat-family /
-- additive / multiplicative / AT TIME ZONE / postfix step is one more level for the rest of its
-- chain; a step at a lower precedence closes the higher levels' chains (their parse functions
-- would have returned), and comparisons add none.
exprBody :: Int -> Bool -> P Expr
exprBody minimum' stopSimilar = do
  base <- getDepth
  start <- getAt
  (left0, acc0) <- primaryA
  let step p counts = do
        let kept = [(q, c) | (q, c) <- counts, q <= p]
            counts'
              | p `elem` [10, 20, 37, 40, 50, 52, 55, 80] = case lookup p kept of
                  Just c -> (p, c + 1) : [x | x@(q, _) <- kept, q /= p]
                  Nothing -> (p, 1) : kept
              | otherwise = kept
        setDepth (base + sum (map snd counts'))
        pure counts'
      loopA left accessible compared counts = do
        -- postfix level (80)
        postfixDone <-
          if 80 >= minimum'
            then do
              c <- take' "::"
              if c
                then Just . Cast left <$> typeName
                else do
                  col <- take' "collate"
                  if col
                    then Just . Collate left <$> identifier
                    else do
                      br <- is "["
                      if br
                        then Just . Access left <$> subscripts
                        else do
                          d <- take' "."
                          if d
                            then do
                              unless (accessible || isField left) $ syntax "syntax error at or near \".\""
                              s <- take' "*"
                              if s then pure (Just (Field left Nothing)) else Just . Field left . Just <$> identifier
                            else pure Nothing
            else pure Nothing
        case postfixDone of
          Just l' -> do
            counts' <- step 80 counts
            loopA l' False compared counts'
          Nothing -> do
            atz <- if 55 >= minimum' then (\a b c -> a && b && c) <$> is "at" <*> ahead 1 "time" <*> ahead 2 "zone" else pure False
            if atz
              then do
                _ <- advance >> advance >> advance
                counts' <- step 55 counts
                z <- operand 56
                loopA (call "timezone" [z, left]) False compared counts'
              else do
                nt <- is "not"
                nxtPred <- or <$> mapM (ahead 1) ["in", "between", "like", "ilike", "similar"]
                let negated = nt && nxtPred
                a <- getAt
                op <- tokAt (a + if negated then 1 else 0)
                simTo <- ahead (if negated then 2 else 1) "to"
                let opText = tText op
                    prec = precedenceOf op
                if
                  | tokIs "similar" op && (stopSimilar || not simTo) -> setDepth base >> pure left
                  | prec < minimum' || prec < 0 -> setDepth base >> pure left
                  | otherwise -> do
                      when (prec == 35 && compared) $ syntax "syntax error: comparison operators do not associate"
                      setAt (a + if negated then 2 else 1)
                      counts' <- step prec counts
                      l' <- infix' opText prec negated (a - start) left
                      loopA l' False (compared || prec == 35) counts'
  loopA left0 acc0 False []

isField :: Expr -> Bool
isField = \case
  Field _ _ -> True
  _ -> False

subscripts :: P [Subscript]
subscripts = go []
  where
    go acc = do
      b <- take' "["
      if not b
        then pure (reverse acc)
        else do
          c <- is ":"
          lo <- if c then pure Nothing else Just <$> expression 0
          slice <- take' ":"
          e <- is "]"
          hi <- if slice && not e then Just <$> expression 0 else pure Nothing
          expect "]"
          go (Subscript lo hi slice : acc)

infix' :: String -> Int -> Bool -> Int -> Expr -> P Expr
infix' op prec negated leftTokens left = case op of
  "is" -> do
    nt <- take' "not"
    nl <- take' "null"
    if nl
      then pure (Unary (if nt then "is not null" else "is null") left)
      else do
        js <- take' "json"
        if js
          then do
            k <- isAny ["value", "scalar", "array", "object"]
            kind <- if k then tText <$> advance else pure "value"
            ww <- isAny ["with", "without"]
            uniq <-
              if ww
                then do
                  w <- take' "with"
                  unless w (expect "without")
                  expect "unique"
                  _ <- take' "keys"
                  pure w
                else pure False
            pure (Unary ("is json:" ++ kind ++ ":" ++ (if uniq then "true" else "false") ++ ":" ++ (if nt then "true" else "false")) left)
          else do
            d <- take' "distinct"
            if d
              then do
                expect "from"
                r <- operand (prec + 1)
                pure (Binary (if nt then "is not distinct from" else "is distinct from") left r)
              else do
                tv <- isAny ["true", "false", "unknown"]
                if tv
                  then do
                    w <- tText <$> advance
                    pure (Unary ("is " ++ (if nt then "not " else "") ++ w) left)
                  else syntax "syntax error: expected NULL, a truth value, or DISTINCT FROM"
  "between" -> do
    sym <- take' "symmetric"
    unless sym (() <$ take' "asymmetric")
    lo <- operand (prec + 1)
    expect "and"
    hi <- operand (prec + 1)
    if sym
      then pure (Between left lo hi negated) >>= \b -> pure (call "$between_symmetric" [b])
      else pure (Between left lo hi negated)
  "in" -> do
    expect "("
    qs <- queryStart
    if qs
      then do
        q <- subquery
        expect ")"
        pure (In left [] (Just q) negated)
      else do
        let loop acc = do
              v <- operand (prec + 1)
              more <- take' ","
              if more then loop (v : acc) else pure (reverse (v : acc))
        vs <- loop []
        expect ")"
        -- each element copies the left operand: tokens × elements is bounded (cost.md §7f)
        when (length vs >= 2 && toInteger leftTokens * toInteger (length vs) > 1048576) $
          failP (sqlError "54001" "IN list expansion exceeds the maximum of 1048576")
        pure (In left vs Nothing negated)
  _
    | op `elem` ["like", "ilike", "similar"] -> do
        when (op == "similar") (expect "to")
        pat <- exprBody (prec + 1) False
        esc <- do
          e <- take' "escape"
          if e then Just <$> operand (prec + 1) else pure Nothing
        if op == "similar"
          then do
            let p = call "similar_to_escape" (pat : maybe [] pure esc)
            pure (Binary (if negated then "not similar" else "similar") left p)
          else do
            let p = maybe pat (\e -> call "like_escape" [pat, e]) esc
            pure (Binary ((if negated then "not " else "") ++ op) left p)
    | isComparison op -> do
        q <- isAny ["any", "some", "all"]
        if q
          then do
            qt <- tText <$> advance
            expect "("
            qs <- queryStart
            (arr, sq) <-
              if qs
                then do
                  s <- subquery
                  pure (Nothing, Just s)
                else do
                  e <- expression 0
                  pure (Just e, Nothing)
            expect ")"
            pure (Quantified (normOp op) left (if qt == "some" then "any" else qt) arr sq)
          else Binary (normOp op) left <$> operand (prec + 1)
    | otherwise -> Binary op left <$> operand (prec + 1)
  where
    normOp o = if o == "!=" then "<>" else o

primary :: P Expr
primary = fst <$> primaryA

-- | A primary plus whether it is a field-access base (a parenthesized expression or subquery).
primaryA :: P (Expr, Bool)
primaryA = do
  t <- peek
  dotNext <- ahead 1 "."
  if
    | isNameTok t && dotNext -> (\e -> (e, False)) <$> qualified
    | tokIs "(" t -> do
        _ <- advance
        eqs <- expressionQueryStart
        if eqs
          then do
            q <- subquery
            expect ")"
            pure (Subquery q, True)
          else do
            e <- expression 0
            c <- take' ","
            if c
              then do
                rest <- sepBy1 (expression 0)
                expect ")"
                pure (RowCtor (e : rest), False)
              else do
                expect ")"
                pure (e, True)
    | otherwise -> (\e -> (e, False)) <$> primaryWord t
  where
    qualified = do
      f <- identifier
      let loop acc = do
            d <- take' "."
            if not d
              then pure (ColName (reverse acc))
              else do
                s <- take' "*"
                if s then pure (Star (reverse acc)) else identifier >>= \n -> loop (n : acc)
      loop [f]

primaryWord :: Token -> P Expr
primaryWord t = do
  p1 <- ahead 1 "("
  b1 <- ahead 1 "["
  let word w = tKind t == TWord && tText t == w
  if
    | word "exists" && p1 -> do
        _ <- advance >> advance
        q <- subquery
        expect ")"
        pure (Exists q)
    | word "array" && b1 -> advance >> arrayCtor
    | word "array" && p1 -> do
        _ <- advance >> advance
        q <- subquery
        expect ")"
        pure (ArrayCtor [] (Just q))
    | word "row" && p1 -> do
        _ <- advance >> advance
        e <- take' ")"
        if e
          then pure (RowCtor [])
          else do
            vs <- sepBy1 (expression 0)
            expect ")"
            pure (RowCtor vs)
    | tokIs "-" t || tokIs "+" t -> do
        _ <- advance
        operand <- expression 60
        case operand of
          Lit k txt | k == LInteger || k == LDecimal ->
            pure $
              if tText t == "-"
                then Lit k (if "-" `isPrefixOf` txt then drop 1 txt else '-' : txt)
                else Lit k txt
          _ -> pure (Unary (tText t) operand)
    | isGenericOp t -> advance >> (Unary (tText t) <$> expression 38)
    | word "not" -> advance >> (Unary "not" <$> expression 30)
    | word "cast" && p1 -> do
        _ <- advance >> advance
        v <- expression 0
        expect "as"
        ty <- typeName
        expect ")"
        pure (Cast v ty)
    | word "case" -> do
        _ <- advance
        w <- is "when"
        input <- if w then pure Nothing else Just <$> expression 0
        let loop acc = do
              wh <- take' "when"
              if not wh
                then pure (reverse acc)
                else do
                  c <- expression 0
                  expect "then"
                  r <- expression 0
                  loop ((c, r) : acc)
        arms <- loop []
        when (null arms) $ syntax "syntax error: CASE requires at least one WHEN"
        el <- take' "else"
        otherwise' <- if el then expression 0 else pure (Lit LWord "null")
        expect "end"
        pure (Conditional input arms otherwise')
    | tKind t == TWord && tText t `elem` ["greatest", "least", "nullif"] && p1 -> do
        let kind = tText t
        _ <- advance >> advance
        let loop acc = do
              bad <- isAny [")", "*", "distinct", "variadic"]
              arrow <- ahead 1 "=>"
              when (bad || arrow) $ syntax ("syntax error in " ++ kind ++ " argument")
              e <- expression 0
              more <- take' ","
              if more then loop (e : acc) else pure (reverse (e : acc))
        args <- loop []
        expect ")"
        fo <- isAny ["filter", "over"]
        when fo $ syntax "syntax error: conditional expression cannot take FILTER or OVER"
        when (kind == "nullif" && length args /= 2) $ syntax "syntax error: NULLIF requires two arguments"
        pure (Extrema kind args)
    | tKind t == TWord && tText t `elem` ["json", "json_scalar", "json_serialize", "json_exists", "json_value", "json_query"] && p1 -> JsonSql <$> jsonSql
    | word "position" && p1 -> do
        _ <- advance >> advance
        needle <- expression 36
        expect "in"
        src <- expression 36
        expect ")"
        pure (call "position" [src, needle])
    | word "extract" && p1 -> do
        _ <- advance >> advance
        u <- peek
        unit <- if tKind u == TString then tText <$> advance else identifier
        expect "from"
        src <- expression 0
        expect ")"
        pure (call "extract" [Lit LString unit, src])
    | word "current_timestamp" && not p1 -> advance >> pure (call "now" [])
    | word "current_timestamp" -> advance >> clockPrecision (call "now" []) "timestamptz"
    | word "current_time" -> failP (featureNotSupported "CURRENT_TIME (time with time zone) is not supported")
    | word "localtime" -> advance >> clockPrecision (call "localtime" []) "time"
    | word "localtimestamp" -> advance >> clockPrecision (call "localtimestamp" []) "timestamp"
    | word "current_date" && not p1 -> advance >> pure (call "current_date" [])
    | word "default" -> advance >> pure Default
    | word "null" || word "true" || word "false" -> advance >> pure (Lit LWord (tText t))
    | tKind t == TInteger -> advance >> pure (Lit LInteger (tText t))
    | tKind t == TDecimal -> advance >> pure (Lit LDecimal (tText t))
    | tKind t == TString -> advance >> pure (Lit LString (tText t))
    | tKind t == TParam -> advance >> pure (Param (read (tText t)))
    | isNameTok t -> nameOrCall t
    | otherwise -> syntax ("syntax error at or near \"" ++ (if tKind t == TEnd then "end of input" else tText t) ++ "\"")

arrayCtor :: P Expr
arrayCtor = nested $ do
  expect "["
  e <- take' "]"
  if e
    then pure (ArrayCtor [] Nothing)
    else do
      vs <- sepBy1 $ do
        b <- is "["
        if b then arrayCtor else expression 0
      expect "]"
      pure (ArrayCtor vs Nothing)

nameOrCall :: Token -> P Expr
nameOrCall t = do
  n0 <- identifier
  let bare = tKind t == TWord
  -- typed-literal multiword spellings
  n <- do
    tz <- isAny ["with", "without"]
    if bare && n0 `elem` ["timestamp", "time"] && tz
      then do
        w <- take' "with"
        unless w (expect "without")
        expect "time"
        expect "zone"
        s <- peek
        unless (tKind s == TString) $ syntax "syntax error: timestamp typed literal requires a string"
        pure (zoneName n0 w)
      else do
        pr <- is "precision"
        a <- getAt
        s1 <- tokAt (a + 1)
        if bare && n0 == "double" && pr && tKind s1 == TString
          then advance >> pure "double precision"
          else do
            vy <- is "varying"
            if bare && n0 == "character" && vy && tKind s1 == TString
              then advance >> pure "character varying"
              else pure (if bare && n0 `elem` ["char", "character", "nchar"] then "bpchar" else n0)
  p <- is "("
  -- typed literal with a typmod: name ( int [, int] ) 'string'
  typedMod <- if p then typmodLiteralAhead else pure False
  if
    | p && typedMod -> do
        _ <- advance
        a1 <- typeNumber
        c <- take' ","
        a2 <- if c then Just <$> typeNumber else pure Nothing
        expect ")"
        tz <- isAny ["with", "without"]
        n' <-
          if tz && n `elem` ["timestamp", "time"]
            then do
              w <- take' "with"
              unless w (expect "without")
              expect "time"
              expect "zone"
              pure (zoneName n w)
            else pure n
        s <- advance
        let n = n'
            ty0 = (plainType n) {tnPrecision = a1, tnMods = a1 : maybe [] pure a2, tnScale = maybe (if n `elem` ["timestamp", "timestamptz", "interval"] then -1 else 0) id a2}
        when (n `elem` ["timestamp", "timestamptz", "interval"] && isJust a2) $ syntax "syntax error: temporal type accepts only one precision modifier"
        iq <- isAny ["year", "month", "day", "hour", "minute", "second"]
        when (n == "interval" && iq) $ syntax "syntax error at or near interval qualifier"
        pure (Cast (Lit LString (tText s)) ty0)
    | p -> advance >> functionCall n bare
    | otherwise -> do
        s <- peek
        -- a reserved word never heads a typed literal (grammar.md §36)
        when (tKind s == TString && bare && n `elem` reservedKeywords) $ syntax ("syntax error at or near \"" ++ tText s ++ "\"")
        if tKind s == TString
          then do
            _ <- advance
            ty <- if n == "interval" then intervalQualifier (plainType n) else pure (plainType n)
            pure (Cast (Lit LString (tText s)) ty)
          else pure (ColName [n])

typmodLiteralAhead :: P Bool
typmodLiteralAhead = do
  a <- getAt
  ts <- mapM tokAt [a .. a + 6]
  let isInt x = tKind x == TInteger
      neg i = tokIs "-" (ts !! i)
  pure $ case () of
    _
      | tokIs "(" (ts !! 0) && isInt (ts !! 1) && tokIs ")" (ts !! 2) && tKind (ts !! 3) == TString -> True
      | tokIs "(" (ts !! 0) && isInt (ts !! 1) && tokIs ")" (ts !! 2) && (tokIs "with" (ts !! 3) || tokIs "without" (ts !! 3)) && tokIs "time" (ts !! 4) && tokIs "zone" (ts !! 5) && tKind (ts !! 6) == TString -> True
      | tokIs "(" (ts !! 0) && isInt (ts !! 1) && tokIs "," (ts !! 2) && isInt (ts !! 3) && tokIs ")" (ts !! 4) && tKind (ts !! 5) == TString -> True
      | tokIs "(" (ts !! 0) && isInt (ts !! 1) && tokIs "," (ts !! 2) && neg 3 && isInt (ts !! 4) && tokIs ")" (ts !! 5) && tKind (ts !! 6) == TString -> True
      | otherwise -> False

functionCall :: Name -> Bool -> P Expr
functionCall name bare = do
  distinct <- take' "distinct"
  dEnd <- isAny [")", ","]
  when (distinct && dEnd) $ syntax "syntax error: DISTINCT requires an argument"
  unless distinct $ do
    al <- is "all"
    nx <- isAny' 1 [")", ","]
    when (al && not nx) (() <$ advance)
  star <- take' "*"
  when (distinct && star) $ syntax "syntax error: DISTINCT cannot take *"
  r <-
    if star
      then expect ")" >> pure (Right ([], []))
      else do
        e <- take' ")"
        if e then pure (Right ([], [])) else argsLoop []
  case r of
    Left special -> pure special
    Right (args, order) -> do
      within <- take' "within"
      order' <-
        if within
          then do
            when (distinct || not (null order)) $ syntax "syntax error: invalid WITHIN GROUP aggregate syntax"
            expect "group"
            expect "("
            expect "order"
            expect "by"
            os <- sepBy1 orderTerm
            expect ")"
            pure os
          else pure order
      filt <- do
        f <- take' "filter"
        if f
          then do
            expect "("
            expect "where"
            e <- expression 0
            expect ")"
            pure (Just e)
          else pure Nothing
      let fc = FuncCall name args distinct star order' filt within
      o <- take' "over"
      if o
        then do
          when (name == "grouping") $ syntax "syntax error: GROUPING cannot take OVER"
          po <- take' "("
          if po
            then do
              ws <- windowSpec
              expect ")"
              pure (WindowCall fc (Just ws) Nothing)
            else WindowCall fc Nothing . Just <$> identifier
        else pure (Call fc)
  where
    isAny' d sps = or <$> mapM (ahead d) sps
    argsLoop acc = do
      when (any isVariadic acc) $ syntax "syntax error: VARIADIC argument must be last"
      v <- take' "variadic"
      t <- peek
      arrow <- ahead 1 "=>"
      arg <-
        if v
          then Unary "variadic" <$> expression 0
          else
            if isNameTok t && arrow
              then do
                pn <- identifier
                expect "=>"
                when (any (sameName pn) acc) $ syntax "syntax error: duplicate argument name"
                NamedArg pn <$> expression 0
              else do
                when (any isNamedArg acc) $ syntax "syntax error: positional argument cannot follow named argument"
                expression' 0 (bare && name == "substring" && null acc)
      let acc' = arg : acc
      special <-
        if bare && length acc' == 1
          then specialForm arg
          else pure Nothing
      case special of
        Just sp -> pure (Left sp)
        Nothing -> do
          more <- take' ","
          if more
            then argsLoop acc'
            else do
              o <- take' "order"
              order <- if o then expect "by" >> sepBy1 orderTerm else pure []
              expect ")"
              pure (Right (reverse acc', order))
    isVariadic (Unary "variadic" _) = True
    isVariadic _ = False
    sameName n (NamedArg m _) = n == m
    sameName _ _ = False
    specialForm first
      | name == "overlay" = do
          pl <- take' "placing"
          if not pl
            then pure Nothing
            else do
              new <- expression 0
              expect "from"
              st <- expression 0
              f <- take' "for"
              cnt <- if f then Just <$> expression 0 else pure Nothing
              expect ")"
              pure (Just (call name ([first, new, st] ++ maybe [] pure cnt)))
      | name == "substring" = do
          ff <- isAny ["from", "for", "similar"]
          if not ff
            then pure Nothing
            else do
              fr <- take' "from"
              args <-
                if fr
                  then do
                    st <- expression 0
                    f <- take' "for"
                    cnt <- if f then Just <$> expression 0 else pure Nothing
                    pure ([first, st] ++ maybe [] pure cnt)
                  else do
                    f <- take' "for"
                    if f
                      then do
                        cnt <- expression 0
                        fr2 <- take' "from"
                        st <- if fr2 then expression 0 else pure (Lit LInteger "1")
                        pure [first, st, cnt]
                      else do
                        expect "similar"
                        st <- expression 0
                        expect "escape"
                        cnt <- expression 0
                        pure [first, st, cnt]
              expect ")"
              pure (Just (call name args))
      | otherwise = pure Nothing

typeNumber :: P Int
typeNumber = do
  neg <- take' "-"
  t <- peek
  unless (tKind t == TInteger) $ syntax "syntax error: expected type modifier"
  _ <- advance
  let v = read (tText t) :: Integer
      r = if neg then negate v else v
  when (r < -2147483648 || r > 2147483647) $ failP (overflow "type modifier out of range")
  pure (fromInteger r)

typeName :: P TypeName
typeName = do
  t <- peek
  let bare = tKind t == TWord
  n0 <- identifier
  n1 <-
    if bare && n0 == "double"
      then do
        p <- take' "precision"
        pure (if p then "double precision" else n0)
      else
        if bare && n0 `elem` ["character", "char", "nchar", "national"]
          then do
            -- the blank-padded character spellings (bpchar.md §1)
            when (n0 == "national") $ do
              c <- isAny ["char", "character"]
              unless c $ syntax "syntax error at or near \"national\""
              () <$ advance
            v <- take' "varying"
            pure (if v then "character varying" else "$char")
          else pure n0
  (prec, scale, mods) <- do
    p <- take' "("
    if not p
      then pure (-1, -1, [])
      else do
        pr <- typeNumber
        when (pr < 0 && n1 `elem` ["timestamp", "timestamptz", "interval", "time"]) $ syntax "syntax error: temporal precision must be non-negative"
        when (pr < 0 && n1 `elem` ["numeric", "decimal", "dec"]) $ failP (sqlError "22023" ("NUMERIC precision " ++ show pr ++ " must be between 1 and 1000"))
        second <- take' ","
        when (second && n1 `elem` ["timestamp", "timestamptz", "interval", "time"]) $ syntax "syntax error: temporal type accepts only one precision modifier"
        sc <- if second then typeNumber else pure 0
        expect ")"
        pure (pr, sc, pr : [sc | second])
  n2 <- do
    tz <- isAny ["with", "without"]
    t1 <- ahead 1 "time"
    if bare && n1 `elem` ["timestamp", "time"] && tz && t1
      then do
        w <- take' "with"
        unless w (expect "without")
        expect "time"
        expect "zone"
        pure (if n1 == "time" then (if w then "timetz" else "time") else if w then "timestamptz" else "timestamp")
      else pure n1
  let ty0 = if n2 == "$char" then TypeName "bpchar" (if prec == -1 then 1 else prec) scale 0 0 mods else TypeName n2 prec scale 0 0 mods
  ty1 <- if n2 == "interval" then intervalQualifier ty0 else pure ty0
  let arrayBound = do
        tok <- peek
        unless (tKind tok == TInteger && (read (tText tok) :: Integer) <= 2147483647) $
          syntax "syntax error: invalid array bound"
        () <$ advance
      dims acc = do
        b <- take' "["
        if not b
          then pure acc
          else do
            e <- is "]"
            unless e arrayBound
            expect "]"
            dims (acc + 1)
  standard <- take' "array"
  d <- if standard then do
      sized <- take' "["
      when sized (arrayBound >> expect "]")
      pure 1
    else dims 0
  pure ty1 {tnDims = d}

-- | The thirteen SQL interval qualifiers, in datetime_units.toml order (codes 1..13).
intervalQualifiers :: [(String, String)]
intervalQualifiers =
  [ ("year", "year"), ("month", "month"), ("day", "day"), ("hour", "hour"), ("minute", "minute"), ("second", "second")
  , ("year to month", "month"), ("day to hour", "hour"), ("day to minute", "minute"), ("day to second", "second")
  , ("hour to minute", "minute"), ("hour to second", "second"), ("minute to second", "second")
  ]

intervalQualifier :: TypeName -> P TypeName
intervalQualifier ty = do
  q <- isAny ["year", "month", "day", "hour", "minute", "second"]
  if not q
    then pure ty
    else do
      when (tnPrecision ty /= -1) $ syntax "syntax error: interval precision cannot precede a qualifier"
      f <- tText <$> advance
      to <- take' "to"
      n <- if to then (\x -> f ++ " to " ++ x) <$> identifier else pure f
      case lookup n (zip (map fst intervalQualifiers) [1 :: Int ..]) of
        Nothing -> syntax "syntax error: invalid interval field qualifier"
        Just code -> do
          let least = snd (intervalQualifiers !! (code - 1))
          p <- take' "("
          prec <-
            if p
              then do
                unless (least == "second") $ syntax "syntax error: interval precision requires SECOND"
                v <- typeNumber
                when (v < 0) $ syntax "syntax error: interval precision must be non-negative"
                expect ")"
                pure v
              else pure (-1)
          pure ty {tnPrecision = prec, tnInterval = code}

-- JSON SQL/JSON forms ----------------------------------------------------------------------------

jsonPathLiteral :: P String
jsonPathLiteral = do
  t <- peek
  unless (tKind t == TString) $ syntax "syntax error: JSON path must be a string literal"
  tText <$> advance

jsonPassing :: P [JsonPassing]
jsonPassing = do
  p <- take' "passing"
  if not p
    then pure []
    else sepBy1 $ do
      v <- expression 0
      f <- take' "format"
      (fmt, enc) <-
        if f
          then do
            expect "json"
            e <- take' "encoding"
            enc <-
              if e
                then do
                  en <- identifier
                  unless (map toLower en `elem` ["utf8", "utf16", "utf32"]) $ failP (sqlError "22023" "unrecognized JSON encoding")
                  pure (Just en)
                else pure Nothing
            pure (True, enc)
          else pure (False, Nothing)
      expect "as"
      n <- identifier
      pure (JsonPassing n v fmt enc)

jsonBehaviors :: String -> P (Maybe JsonBehavior, Maybe JsonBehavior)
jsonBehaviors kind = go Nothing Nothing
  where
    go em er = do
      stop <- isAny [")", ","]
      if stop
        then pure (em, er)
        else do
          d <- take' "default"
          (b, v) <-
            if d
              then do
                when (kind == "exists") $ syntax "syntax error: EXISTS does not accept DEFAULT"
                e <- expression 0
                pure ("default", Just e)
              else do
                e <- take' "empty"
                if e
                  then do
                    o <- take' "object"
                    if o then pure ("object", Nothing) else take' "array" >> pure ("array", Nothing)
                  else do
                    w <- isAny ["error", "null", "true", "false", "unknown"]
                    unless w $ syntax "syntax error: expected JSON behavior"
                    k <- tText <$> advance
                    pure (k, Nothing)
          expect "on"
          oe <- take' "empty"
          if oe
            then do
              when (kind == "exists" || isJust em) $ syntax "syntax error: invalid ON EMPTY clause"
              go (Just (JsonBehavior b v)) er
            else do
              expect "error"
              when (isJust er) $ syntax "syntax error: duplicate ON ERROR clause"
              go em (Just (JsonBehavior b v))

jsonSql :: P JsonSqlCall
jsonSql = do
  kind <- tText <$> advance
  expect "("
  ctx <- expression 0
  fmt <- do
    f <- take' "format"
    if f then expect "json" >> pure True else pure False
  let isQuery = kind `elem` ["json_exists", "json_value", "json_query"]
  (path, passing) <-
    if isQuery
      then do
        expect ","
        p <- jsonPathLiteral
        ps <- jsonPassing
        pure (Just p, ps)
      else pure (Nothing, [])
  ret <- do
    r <- take' "returning"
    if not r
      then pure Nothing
      else do
        when (kind `elem` ["json_scalar", "json_exists"]) $ syntax "syntax error: RETURNING is not allowed here"
        ty <- typeName
        f <- take' "format"
        when f (expect "json")
        pure (Just ty)
  (uniq, wrapper, omit) <-
    if kind == "json"
      then do
        ww <- isAny ["with", "without"]
        if ww
          then do
            w <- take' "with"
            unless w (expect "without")
            expect "unique"
            _ <- take' "keys"
            pure (w, "without", False)
          else pure (False, "without", False)
      else
        if kind == "json_query"
          then do
            (wr) <- wrapperClause
            om <- quotesClause
            pure (False, wr, om)
          else pure (False, "without", False)
  (em, er) <- if isQuery then jsonBehaviorsUntilClose kind else pure (Nothing, Nothing)
  expect ")"
  pure (JsonSqlCall kind ctx path passing ret wrapper omit em er uniq fmt)
  where
    jsonBehaviorsUntilClose k = jsonBehaviors (if k == "json_exists" then "exists" else k)

wrapperClause :: P String
wrapperClause = do
  w <- take' "with"
  if w
    then do
      c <- take' "conditional"
      unless c (() <$ take' "unconditional")
      _ <- take' "array"
      expect "wrapper"
      pure (if c then "conditional" else "unconditional")
    else do
      wo <- take' "without"
      when wo $ take' "array" >> expect "wrapper"
      pure "without"

quotesClause :: P Bool
quotesClause = do
  k <- isAny ["keep", "omit"]
  if not k
    then pure False
    else do
      o <- take' "omit"
      unless o (expect "keep")
      expect "quotes"
      on <- take' "on"
      when on (expect "scalar" >> expect "string")
      pure o

jsonTable :: P JsonTable
jsonTable = do
  expect "json_table"
  expect "("
  ctx <- expression 0
  expect ","
  path <- jsonPathLiteral
  pn <- do
    a <- take' "as"
    if a then Just <$> identifier else pure Nothing
  passing <- jsonPassing
  (cols, _) <- jsonTableColumns (maybe S.empty S.singleton pn)
  pl <- take' "plan"
  when pl $ failP (featureNotSupported "JSON_TABLE PLAN clauses are not supported")
  expect ")"
  al <- sourceAlias
  als <- if isJust al then optionalNames else pure []
  pure (JsonTable ctx path pn passing cols al als)

jsonTableColumns :: S.Set Name -> P ([JsonTableColumn], S.Set Name)
jsonTableColumns names0 = nested $ do
  expect "columns"
  expect "("
  let loop acc seen ordinal = do
        nst <- take' "nested"
        (col, seen', ordinal') <-
          if nst
            then do
              _ <- take' "path"
              p <- jsonPathLiteral
              a <- take' "as"
              nm <- if a then Just <$> identifier else pure Nothing
              seen1 <- case nm of
                Just n | S.member n seen -> failP (sqlError "42712" "duplicate JSON_TABLE column or path name")
                Just n -> pure (S.insert n seen)
                Nothing -> pure seen
              (children, seen2) <- jsonTableColumns seen1
              pure (JsonTableColumn Nothing Nothing (Just p) nm "nested" False "without" False Nothing Nothing children, seen2, ordinal)
            else do
              n <- identifier
              when (S.member n seen) $ failP (sqlError "42712" "duplicate JSON_TABLE column or path name")
              let seen1 = S.insert n seen
              f <- take' "for"
              if f
                then do
                  expect "ordinality"
                  when ordinal $ syntax "syntax error: only one FOR ORDINALITY column is allowed"
                  pure (JsonTableColumn (Just n) (Just (plainType "i64")) Nothing Nothing "ordinality" False "without" False Nothing Nothing [], seen1, True)
                else do
                  ty <- typeName
                  fmt <- do
                    fm <- take' "format"
                    if fm then expect "json" >> pure True else pure False
                  ex <- take' "exists"
                  let kind = if ex then "exists" else "regular"
                  pth <- do
                    p <- take' "path"
                    if p then jsonPathLiteral else pure ("$." ++ jsonQuoteKey n)
                  wr <- wrapperClause
                  om <- quotesClause
                  (em, er) <- jsonBehaviors kind
                  pure (JsonTableColumn (Just n) (Just ty) (Just pth) Nothing kind fmt wr om em er [], seen1, ordinal)
        more <- take' ","
        if more then loop (col : acc) seen' ordinal' else pure (reverse (col : acc), seen')
  r <- loop [] names0 False
  expect ")"
  pure r

-- | A JSON string literal for a column name used as the default path member.
jsonQuoteKey :: String -> String
jsonQuoteKey s = "\"" ++ concatMap esc s ++ "\""
  where
    esc c = case c of
      '"' -> "\\\""
      '\\' -> "\\\\"
      '\n' -> "\\n"
      '\t' -> "\\t"
      '\r' -> "\\r"
      _ | fromEnum c < 0x20 -> "\\u" ++ pad4 (showHex' (fromEnum c))
      _ -> [c]
    pad4 x = replicate (4 - length x) '0' ++ x
    showHex' n = let go 0 a = if null a then "0" else a; go m a = go (m `div` 16) ("0123456789abcdef" !! (m `mod` 16) : a) in go n ""

_unusedDigit :: Char -> Bool
_unusedDigit = isDigit

-- | A clock reader's optional `(p)` (time.md §8): `()` is the bare call, `(p)` a cast to the
-- precision type; p is an unsigned integer literal.
clockPrecision :: Expr -> String -> P Expr
clockPrecision base ty = do
  p <- take' "("
  if not p
    then pure base
    else do
      e <- take' ")"
      if e
        then pure base
        else do
          t <- peek
          unless (tKind t == TInteger) $ syntax ("syntax error at or near \"" ++ tText t ++ "\"")
          _ <- advance
          expect ")"
          let n = read (tText t) :: Integer
          pure (Cast base (TypeName ty (fromInteger (min 6 n)) (-1) 0 0 []))

-- | `timestamp`/`time` WITH or WITHOUT TIME ZONE as a type name (timetz is 0A000 at resolve).
zoneName :: String -> Bool -> String
zoneName n w
  | n == "time" = if w then "timetz" else "time"
  | otherwise = if w then "timestamptz" else "timestamp"
