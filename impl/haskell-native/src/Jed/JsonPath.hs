-- | The SQL/JSON path language compiler (spec/design/jsonpath.md §2): PostgreSQL's jsonpath scanner
-- (longest match, trailing junk, escapes, comments), the precedence grammar with the nesting gate,
-- and the canonical render (`jsonpath_out`, with jed's always-parenthesized operator-with-accessors).
module Jed.JsonPath
  ( compileJsonPath
  , parseStoredPath
  , renderPath
  , renderJsonPathString
  , regexModeFor
  ) where

import Control.Monad (forM_, unless, when)
import Data.Bits (shiftL, (.&.), (.|.))
import Data.Char (chr, isDigit, isHexDigit, ord, toLower)
import Data.List (isPrefixOf, nub)
import Jed.Decimal
import Jed.Error
import Jed.JsonTypes
import Jed.Regex (Mode (..), compileRegex, defaultMode, foldPattern)
import Jed.Utf8 (utf8Length)

-- Lexer -------------------------------------------------------------------------------------------

data Tok
  = TSym String
  | TStr String
  | TNum String
  | TName String -- ^ decoded unquoted name
  | TVar String
  | TEnd
  deriving (Eq, Show)

syntaxErr :: String -> SqlError
syntaxErr m = sqlError "42601" m

isSpecial :: Char -> Bool
isSpecial c = c `elem` ("?%$.[]{}()|&!=<>@#,*:-+/" :: String)

isBlank :: Char -> Bool
isBlank c = c `elem` (" \t\n\r\f" :: String)

-- | A character that may continue an unquoted name (PostgreSQL's {other}).
isOther :: Char -> Bool
isOther c = not (isSpecial c) && not (isBlank c) && c /= '"' && c /= '\\'

byteLen :: String -> Int
byteLen = utf8Length

lexPath :: String -> Result [Tok]
lexPath = go []
  where
    go acc s = case s of
      [] -> Right (reverse (TEnd : acc))
      (c : rest)
        | isBlank c -> go acc rest
      ('/' : '*' : rest) -> skipComment rest >>= go acc
      ('"' : rest) -> do
        (str, rest') <- quoted rest
        go (TStr str : acc) rest'
      ('$' : '"' : rest) -> do
        (str, rest') <- quoted rest
        go (TVar str : acc) rest'
      ('$' : rest@(c : _))
        | isOther c ->
            let (nm, rest') = span isOther rest
             in go (TVar nm : acc) rest'
      ('.' : rest@(d : _))
        | isDigit d -> number s >>= \(t, rest') -> go (t : acc) rest'
      (c : _)
        | isDigit c -> do
            let ln = byteLen (fst (spanName s))
                (ld, _) = decimalFamily s
                (lh, lu) = hexFamily s
            -- a tie with a 0x/0o/0b form goes to the name; with a `_`-separated integer, to the number
            if ln > ld && ln >= lh && ln > lu
              then name s >>= \(r, nm) -> go (maybe acc (\n -> TName n : acc) nm) r
              else number s >>= \(t, rest') -> go (t : acc) rest'
      _ -> case [op | op <- ["==", "!=", "<>", "<=", ">=", "&&", "||", "**"], op `isPrefixOf` s] of
        (op : _) -> go (TSym op : acc) (drop 2 s)
        [] -> case s of
          (c : rest)
            | isSpecial c -> go (TSym [c] : acc) rest
            | otherwise -> name s >>= \(r, nm) -> go (maybe acc (\n -> TName n : acc) nm) r
          [] -> Right (reverse (TEnd : acc))
    skipComment s = case s of
      ('*' : '/' : rest) -> Right rest
      (_ : rest) -> skipComment rest
      [] -> Left (syntaxErr "unexpected end of comment")
    -- the raw extent of an unquoted name (escapes included)
    spanName s = case s of
      ('\\' : 'u' : '{' : rest) ->
        let (inside, after) = break (== '}') rest
            (a, b) = spanName (drop 1 after)
         in ("\\u{" ++ inside ++ take 1 after ++ a, b)
      ('\\' : c : rest) -> let (a, b) = spanName rest in ('\\' : c : a, b)
      (c : rest) | isOther c -> let (a, b) = spanName rest in (c : a, b)
      _ -> ([], s)
    -- an unquoted name; Nothing when it runs straight into a comment (PostgreSQL discards it)
    name s = do
      let (raw, rest) = spanName s
      when (null raw) $ Left (syntaxErr ("syntax error at or near \"" ++ take 1 s ++ "\""))
      when (raw == "\\") $ Left (syntaxErr "unexpected end after backslash")
      decoded <- decodeEscapes raw
      if "/*" `isPrefixOf` rest then Right (rest, Nothing) else Right (rest, Just decoded)
    number s = do
      let (len, junk) = decimalFamily s
          (txt, rest) = splitAt (length (takeChars len s)) s
      when junk $ Left (syntaxErr "trailing junk after numeric literal")
      case rest of
        (e : r) | e `elem` ("eE" :: String), (sg : _) <- r, sg `elem` ("+-" :: String) -> Left (syntaxErr "invalid numeric literal")
        _ -> pure ()
      Right (TNum txt, rest)
    takeChars n s = takeBytes n s
    takeBytes n s = case s of
      (c : rest) | n > 0 -> c : takeBytes (n - byteLen [c]) rest
      _ -> []

-- | The decimal-family number at the front (its byte length, and whether one junk byte follows).
decimalFamily :: String -> (Int, Bool)
decimalFamily s =
  let (intPart, r1) = case s of
        ('0' : r) -> ("0", r)
        (c : _) | isDigit c -> span isDigit s
        _ -> ("", s)
      (fracPart, r2) = case r1 of
        ('.' : r) | not (null intPart) -> let (ds, r') = span isDigit r in ('.' : ds, r')
        ('.' : r@(d : _)) | null intPart && isDigit d -> let (ds, r') = span isDigit r in ('.' : ds, r')
        _ -> ("", r1)
      (expPart, r3) = case r2 of
        (e : r) | e `elem` ("eE" :: String) ->
          let (sg, r') = case r of
                (x : y) | x `elem` ("+-" :: String) -> ([x], y)
                _ -> ([], r)
              (ds, r'') = span isDigit r'
           in if null ds then ("", r2) else (e : sg ++ ds, r'')
        _ -> ("", r2)
      tok = intPart ++ fracPart ++ expPart
      junk = case r3 of
        (c : _) -> isOther c
        [] -> False
   in (byteLen tok + (if junk then 1 else 0), junk)

-- | The longest PostgreSQL 16+ non-decimal / separated integer form at the front, plus a junk byte.
hexFamily :: String -> (Int, Int)
hexFamily s =
  let base :: String -> (Char -> Bool) -> Int
      base pre ok = case s of
        ('0' : x : rest) | x `elem` pre -> let ds = takeSep ok rest in if null ds then 0 else 2 + length ds + junkAfter (drop (length ds) rest)
        _ -> 0
      takeSep ok r = case r of
        ('_' : c : rest) | ok c -> '_' : c : takeSep ok rest
        (c : rest) | ok c -> c : takeSep ok rest
        _ -> []
      underscored = case s of
        (c : _) | isDigit c && c /= '0' -> let ds = takeSep isDigit s in if '_' `elem` ds then length ds + junkAfter (drop (length ds) s) else 0
        _ -> 0
      junkAfter r = case r of
        (c : _) | isOther c -> 1
        _ -> 0
   in (maximum [base "xX" isHexDigit, base "oO" (`elem` ("01234567" :: String)), base "bB" (`elem` ("01" :: String))], underscored)

-- | A double-quoted string body up to its closing quote, escapes decoded.
quoted :: String -> Result (String, String)
quoted s = do
  (raw, rest) <- scanQuoted s
  decoded <- decodeEscapes raw
  pure (decoded, rest)
  where
    scanQuoted r = case r of
      ('\\' : c : rest) -> (\(a, b) -> ('\\' : c : a, b)) <$> scanQuoted rest
      ['\\'] -> Left (syntaxErr "unexpected end of quoted string")
      ('"' : rest) -> Right ([], rest)
      (c : rest) -> (\(a, b) -> (c : a, b)) <$> scanQuoted rest
      [] -> Left (syntaxErr "unexpected end of quoted string")

-- | PostgreSQL's jsonpath escapes (§2.1).
decodeEscapes :: String -> Result String
decodeEscapes s = case s of
  [] -> Right []
  ('\\' : 'u' : _) -> do
    (cps, rest) <- uRun s
    cs <- combine cps
    (cs ++) <$> decodeEscapes rest
  ('\\' : 'x' : rest) -> case rest of
    (a : b : r) | isHexDigit a && isHexDigit b -> do
      let cp = hexVal [a, b]
      when (cp == 0) $ Left nulErr
      (chr cp :) <$> decodeEscapes r
    _ -> Left (syntaxErr "invalid hexadecimal character sequence")
  ('\\' : c : rest) ->
    let d = case c of
          'b' -> '\b'
          'f' -> '\f'
          'n' -> '\n'
          'r' -> '\r'
          't' -> '\t'
          'v' -> '\v'
          _ -> c
     in (d :) <$> decodeEscapes rest
  ['\\'] -> Left (syntaxErr "unexpected end after backslash")
  (c : rest) -> (c :) <$> decodeEscapes rest
  where
    nulErr = sqlError "22P05" "unsupported Unicode escape sequence"
    hexVal = foldl (\acc ch -> acc * 16 + hexDigit ch) 0
    hexDigit ch
      | isDigit ch = ord ch - ord '0'
      | otherwise = ord (toLower ch) - ord 'a' + 10
    -- a run of consecutive \u escapes, syntax-checked whole before decoding
    uRun r = case r of
      ('\\' : 'u' : '{' : rest) -> do
        let (ds, after) = span isHexDigit rest
        case after of
          ('}' : more) | not (null ds) && length ds <= 6 -> do
            (cps, rest') <- uRun more
            pure (hexVal ds : cps, rest')
          _ -> Left (syntaxErr "invalid Unicode escape sequence")
      ('\\' : 'u' : rest) -> case rest of
        (a : b : c : d : more) | all isHexDigit [a, b, c, d] -> do
          (cps, rest') <- uRun more
          pure (hexVal [a, b, c, d] : cps, rest')
        _ -> Left (syntaxErr "invalid Unicode escape sequence")
      _ -> Right ([], r)
    combine cps = case cps of
      [] -> Right []
      (h : rest)
        | h > 0x10FFFF -> Left (syntaxErr "invalid Unicode code point")
        | h == 0 -> Left nulErr
        | h >= 0xD800 && h <= 0xDBFF -> case rest of
            (l : more) | l >= 0xDC00 && l <= 0xDFFF -> (chr (0x10000 + ((h - 0xD800) `shiftL` 10) + (l - 0xDC00)) :) <$> combine more
            (l : _) | l >= 0xD800 && l <= 0xDBFF -> Left (surrogate "Unicode high surrogate must not follow a high surrogate.")
            _ -> Left (surrogate "Unicode low surrogate must follow a high surrogate.")
        | h >= 0xDC00 && h <= 0xDFFF -> Left (surrogate "Unicode low surrogate must follow a high surrogate.")
        | otherwise -> (chr h :) <$> combine rest
    surrogate d = sqlError "22P02" ("invalid input syntax for type jsonpath: " ++ d)

-- Parser ------------------------------------------------------------------------------------------

data Node = NE JPExpr | NP JPPred

maxDepth :: Int
maxDepth = 256

-- | Parser state: tokens, nesting depth, and (whether `last` is allowed, whether `@` is).
newtype PP a = PP {runPP :: ([Tok], Int, (Bool, Bool)) -> Result (a, ([Tok], Int, (Bool, Bool)))}

instance Functor PP where
  fmap f (PP g) = PP $ \s -> fmap (\(a, s') -> (f a, s')) (g s)

instance Applicative PP where
  pure a = PP $ \s -> Right (a, s)
  PP f <*> PP g = PP $ \s -> do
    (h, s1) <- f s
    (a, s2) <- g s1
    pure (h a, s2)

instance Monad PP where
  PP g >>= k = PP $ \s -> do
    (a, s1) <- g s
    runPP (k a) s1

failP :: SqlError -> PP a
failP e = PP $ \_ -> Left e

peekT :: PP Tok
peekT = PP $ \s@(ts, _, _) -> Right (head (ts ++ [TEnd]), s)

peek2 :: PP Tok
peek2 = PP $ \s@(ts, _, _) -> Right (head (drop 1 ts ++ [TEnd]), s)

advanceT :: PP Tok
advanceT = PP $ \(ts, d, l) -> case ts of
  (t : rest) -> Right (t, (rest, d, l))
  [] -> Right (TEnd, ([], d, l))

nested :: PP a -> PP a
nested p = do
  PP $ \(ts, d, l) -> if d + 1 > maxDepth then Left (sqlError "54001" "jsonpath is too complex: nesting exceeds 256") else Right ((), (ts, d + 1, l))
  r <- p
  PP $ \(ts, d, l) -> Right ((), (ts, d - 1, l))
  pure r

withLast :: Bool -> PP a -> PP a
withLast on p = do
  old <- PP $ \s@(_, _, (l, _)) -> Right (l, s)
  PP $ \(ts, d, (_, f)) -> Right ((), (ts, d, (on, f)))
  r <- p
  PP $ \(ts, d, (_, f)) -> Right ((), (ts, d, (old, f)))
  pure r

-- | Parse inside a filter, where `@` is allowed.
inFilter :: PP a -> PP a
inFilter p = do
  old <- PP $ \s@(_, _, (_, f)) -> Right (f, s)
  PP $ \(ts, d, (l, _)) -> Right ((), (ts, d, (l, True)))
  r <- p
  PP $ \(ts, d, (l, _)) -> Right ((), (ts, d, (l, old)))
  pure r

currentAllowed :: PP Bool
currentAllowed = PP $ \s@(_, _, (_, f)) -> Right (f, s)

lastAllowed :: PP Bool
lastAllowed = PP $ \s@(_, _, (l, _)) -> Right (l, s)

unexpected :: Tok -> PP a
unexpected t = failP (syntaxErr ("syntax error at or near " ++ tokText t ++ " of jsonpath input"))
  where
    tokText x = case x of
      TSym o -> "\"" ++ o ++ "\""
      TStr v -> "\"" ++ v ++ "\""
      TNum v -> "\"" ++ v ++ "\""
      TName v -> "\"" ++ v ++ "\""
      TVar v -> "\"$" ++ v ++ "\""
      TEnd -> "end"

sym :: String -> PP ()
sym o = do
  t <- advanceT
  unless (t == TSym o) (unexpected t)

isSym :: String -> Tok -> Bool
isSym o t = t == TSym o

-- | A keyword: ASCII case-insensitive, except null/true/false which are lowercase only.
kw :: String -> Tok -> Bool
kw k t = case t of
  TName n
    | k `elem` ["null", "true", "false"] -> n == k
    | otherwise -> map toLowerA n == k
  _ -> False
  where
    toLowerA c = if c >= 'A' && c <= 'Z' then toLower c else c

methodNames :: [String]
methodNames = ["type", "size", "double", "ceiling", "floor", "abs", "keyvalue", "bigint", "boolean", "integer", "number", "string", "date", "decimal", "datetime", "time", "time_tz", "timestamp", "timestamp_tz"]

compileJsonPath :: String -> Result JsonPath
compileJsonPath src = do
  jp <- parseStoredPath src
  -- the canonical text must itself be compilable within the nesting limit (§8)
  let canon = renderPath jp
  _ <- parseStoredPath canon
  pure jp {jpCanonical = canon}

-- A stored value retains its original spelling, even when the renderer
-- would choose another equivalent form.
parseStoredPath :: String -> Result JsonPath
parseStoredPath src = do
  toks <- lexPath src
  when (toks == [TEnd]) $ Left (sqlError "22P02" "invalid input syntax for type jsonpath")
  (jp, _) <- runPP top (toks, 0, (False, False))
  pure jp {jpCanonical = src}
  where
    top = do
      t <- peekT
      strict <-
        if kw "strict" t
          then advanceT >> pure True
          else if kw "lax" t then advanceT >> pure False else pure False
      t2 <- peekT
      when (t2 == TEnd) $ failP (syntaxErr "syntax error at end of jsonpath input")
      n <- orLevel
      e <- peekT
      unless (e == TEnd) (unexpected e)
      pure (JsonPath strict (case n of NE x -> BodyExpr x; NP p -> BodyPred p) "")

asPred :: Node -> PP JPPred
asPred n = case n of
  NP p -> pure p
  NE _ -> failP (syntaxErr "syntax error: a predicate is required here")

asExpr :: Node -> PP JPExpr
asExpr n = case n of
  NE e -> pure e
  NP _ -> failP (syntaxErr "syntax error: an expression is required here")

orLevel :: PP Node
orLevel = do
  l <- andLevel
  loop l
  where
    loop l = do
      t <- peekT
      if isSym "||" t
        then do
          _ <- advanceT
          lp <- asPred l
          r <- nested andLevel >>= asPred
          loop (NP (POr lp r))
        else pure l

andLevel :: PP Node
andLevel = do
  l <- notLevel
  loop l
  where
    loop l = do
      t <- peekT
      if isSym "&&" t
        then do
          _ <- advanceT
          lp <- asPred l
          r <- nested notLevel >>= asPred
          loop (NP (PAnd lp r))
        else pure l

notLevel :: PP Node
notLevel = do
  t <- peekT
  if isSym "!" t
    then do
      _ <- advanceT
      nx <- peekT
      inner <- nested $ case nx of
        TSym "(" -> do
          _ <- advanceT
          n <- orLevel
          sym ")"
          p <- asPred n
          -- `!(p) is unknown` is not a form
          pure p
        _ | kw "exists" nx -> existsPred
        _ -> unexpected nx
      pure (NP (PNot inner))
    else cmpLevel

existsPred :: PP JPPred
existsPred = do
  _ <- advanceT
  sym "("
  e <- nested (additive >>= asExpr)
  sym ")"
  pure (PExists e)

cmpLevel :: PP Node
cmpLevel = do
  l <- additive
  t <- peekT
  case t of
    TSym o | o `elem` ["==", "!=", "<>", "<", "<=", ">", ">="] -> do
      _ <- advanceT
      le <- asExpr l
      r <- additive >>= asExpr
      pure (NP (PCmp (if o == "<>" then "!=" else o) le r))
    _ | kw "like_regex" t -> do
          _ <- advanceT
          le <- asExpr l
          pat <- advanceT
          p <- case pat of
            TStr s -> pure s
            _ -> unexpected pat
          f <- peekT
          flags <-
            if kw "flag" f
              then do
                _ <- advanceT
                ft <- advanceT
                case ft of
                  TStr s -> pure s
                  _ -> unexpected ft
              else pure ""
          canonFlags <- either failP pure (checkFlags flags)
          either failP pure (compileRegex (regexModeFor canonFlags) (if 'i' `elem` canonFlags then foldPattern p else p)) >> pure ()
          pure (NP (PLike le p canonFlags))
      | kw "starts" t -> do
          _ <- advanceT
          w <- advanceT
          unless (kw "with" w) (unexpected w)
          le <- asExpr l
          rt <- advanceT
          r <- case rt of
            TStr s -> pure (Left s)
            TVar v -> pure (Right v)
            _ -> unexpected rt
          pure (NP (PStarts le r))
    _ -> pure l

-- | The like_regex flags in canonical order `i s m x q`, duplicates dropped (§2.3, §4.3).
checkFlags :: String -> Result String
checkFlags fs = do
  forM_ fs $ \c -> unless (c `elem` ("ismxq" :: String)) $ Left (syntaxErr ("Unrecognized flag character \"" ++ [c] ++ "\" in LIKE_REGEX predicate."))
  when ('x' `elem` fs && 'q' `notElem` fs) $ Left (sqlError "0A000" "XQuery \"x\" flag (expanded regular expressions) is not implemented")
  pure [c | c <- "ismxq", c `elem` fs]

-- | The regex VM mode a flag set selects (§4.3).
regexModeFor :: String -> Mode
regexModeFor fs =
  let q = 'q' `elem` fs
      dotAll = 's' `elem` fs && not q
   in defaultMode {mNlStop = not dotAll, mDotAll = dotAll, mLineAnchor = 'm' `elem` fs && not q, mQuote = q}

additive :: PP Node
additive = do
  l <- multiplicative
  loop l
  where
    loop l = do
      t <- peekT
      case t of
        TSym o | o `elem` ["+", "-"] -> do
          _ <- advanceT
          le <- asExpr l
          r <- nested multiplicative >>= asExpr
          loop (NE (JPBin o le r))
        _ -> pure l

multiplicative :: PP Node
multiplicative = do
  l <- unary
  loop l
  where
    loop l = do
      t <- peekT
      case t of
        TSym o | o `elem` ["*", "/", "%"] -> do
          _ <- advanceT
          le <- asExpr l
          r <- nested unary >>= asExpr
          loop (NE (JPBin o le r))
        _ -> pure l

unary :: PP Node
unary = do
  t <- peekT
  case t of
    TSym o | o `elem` ["+", "-"] -> do
      _ <- advanceT
      inner <- nested unary >>= asExpr
      -- a sign applied to a bare number literal folds into it (PostgreSQL's grammar)
      pure . NE $ case inner of
        JPLit (JNumber d) | o == "-" -> JPLit (JNumber (decNegate d))
        JPLit (JNumber d) -> JPLit (JNumber d)
        _ -> JPUn o inner
    _ -> accessorExpr

accessorExpr :: PP Node
accessorExpr = do
  t <- peekT
  base <- case t of
    TSym "(" -> do
      _ <- advanceT
      n <- nested orLevel
      sym ")"
      nx <- peekT
      case n of
        NP p | kw "is" nx -> do
          _ <- advanceT
          u <- advanceT
          unless (kw "unknown" u) (unexpected u)
          pure (NP (PUnknown p))
        NE e -> pure (NE (JPParen e))
        _ -> pure n
    TSym "$" -> advanceT >> pure (NE JPRoot)
    TSym "@" -> do
      ok <- currentAllowed
      unless ok $ failP (syntaxErr "@ is not allowed in root expressions")
      _ <- advanceT
      pure (NE JPCurrent)
    TVar v -> advanceT >> pure (NE (JPVar v))
    TStr s -> advanceT >> pure (NE (JPLit (JString s)))
    TNum n -> do
      _ <- advanceT
      d <- either (\_ -> failP (syntaxErr "invalid numeric literal")) pure (decParse n)
      pure (NE (JPLit (JNumber d)))
    _ | kw "true" t -> advanceT >> pure (NE (JPLit (JBool True)))
      | kw "false" t -> advanceT >> pure (NE (JPLit (JBool False)))
      | kw "null" t -> advanceT >> pure (NE (JPLit JNull))
      | kw "last" t -> do
          ok <- lastAllowed
          unless ok $ failP (syntaxErr "LAST is allowed only in array subscripts")
          _ <- advanceT
          pure (NE JPLast)
      | kw "exists" t -> do
          p <- existsPred
          nx <- peekT
          when (any (`isSym` nx) [".", "[", "?"]) (unexpected nx)
          pure (NP p)
      | otherwise -> unexpected t
  accs <- accessors
  if null accs
    then pure (case base of NE (JPParen e) -> NE e; _ -> base)
    else case base of
      NE e -> pure (NE (JPPath e accs))
      NP p -> pure (NE (JPPath (JPPredVal p) accs))

accessors :: PP [JPAcc]
accessors = do
  t <- peekT
  case t of
    TSym "." -> do
      _ <- advanceT
      n <- peekT
      a <- case n of
        TSym "*" -> advanceT >> pure AWildMember
        TSym "**" -> do
          _ <- advanceT
          b <- peekT
          if isSym "{" b
            then do
              _ <- advanceT
              lo <- level
              x <- peekT
              hi <-
                if kw "to" x
                  then advanceT >> level
                  else pure lo
              sym "}"
              pure (AAny lo hi)
            else pure (AAny 0 (-1))
        TStr s -> advanceT >> pure (AMember s)
        TName nm -> do
          _ <- advanceT
          p <- peekT
          let lower = map toLower nm
          if isSym "(" p && lower `elem` methodNames
            then method lower
            else pure (AMember nm)
        _ -> unexpected n
      (a :) <$> accessors
    TSym "[" -> do
      _ <- advanceT
      n <- peekT
      a <-
        if isSym "*" n
          then do
            _ <- advanceT
            sym "]"
            pure AWildElem
          else nested $ withLast True $ do
            subs <- subscripts
            sym "]"
            pure (ASubs subs)
      (a :) <$> accessors
    TSym "?" -> do
      _ <- advanceT
      sym "("
      p <- nested (inFilter orLevel) >>= asPred
      sym ")"
      (AFilter p :) <$> accessors
    TSym "**" -> unexpected t
    _ -> pure []
  where
    subscripts = do
      a <- additive >>= asExpr
      x <- peekT
      b <-
        if kw "to" x
          then advanceT >> (Just <$> (additive >>= asExpr))
          else pure Nothing
      c <- peekT
      rest <- if isSym "," c then advanceT >> subscripts else pure []
      pure ((a, b) : rest)
    level = do
      t <- advanceT
      case t of
        TNum n | all isDigit n -> do
          let v = read n :: Integer
          when (v > 2147483647) $ failP (sqlError "22003" ("value \"" ++ n ++ "\" is out of range for type integer"))
          pure (fromInteger v)
        _ | kw "last" t -> pure (-1)
        _ -> unexpected t
    method nm = do
      sym "("
      args <- case nm of
        "decimal" -> intArgs
        "datetime" -> do
          x <- peekT
          case x of
            TStr s -> advanceT >> pure [JString s]
            _ -> pure []
        _ | nm `elem` ["time", "time_tz", "timestamp", "timestamp_tz"] -> do
          x <- peekT
          case x of
            TNum n | all isDigit n -> advanceT >> pure [JNumber (either (const (decZero 0)) id (decParse n))]
            _ -> pure []
        _ -> pure []
      when (nm == "decimal" && length args > 2) $ failP (syntaxErr "invalid input syntax: .decimal() can only have an optional precision[,scale]")
      sym ")"
      pure (AMethod nm args)
    intArgs = do
      x <- peekT
      if isSym ")" x
        then pure []
        else do
          a <- signedInt
          y <- peekT
          if isSym "," y
            then do
              _ <- advanceT
              b <- signedInt
              z <- peekT
              if isSym "," z then failP (syntaxErr "invalid input syntax: .decimal() can only have an optional precision[,scale]") else pure [a, b]
            else pure [a]
    signedInt = do
      t <- advanceT
      (neg, t') <- case t of
        TSym "-" -> (,) True <$> advanceT
        TSym "+" -> (,) False <$> advanceT
        _ -> pure (False, t)
      case t' of
        TNum n | all isDigit n -> pure (JNumber (decFromInteger ((if neg then negate else id) (read n))))
        _ -> unexpected t'

-- Render ------------------------------------------------------------------------------------------

-- | The canonical text (`jsonpath_out`, §2.3).
renderPath :: JsonPath -> String
renderPath jp =
  (if jpStrict jp then "strict " else "")
    ++ case jpBody jp of
      BodyExpr e -> renderExprTop e
      BodyPred p -> renderPredTop p

renderExprTop :: JPExpr -> String
renderExprTop e = case e of
  JPBin {} -> "(" ++ renderExpr e ++ ")"
  JPUn {} -> "(" ++ renderExpr e ++ ")"
  _ -> renderExpr e

renderPredTop :: JPPred -> String
renderPredTop p = case p of
  PNot _ -> renderPred p
  PExists _ -> renderPred p
  PUnknown _ -> renderPred p
  _ -> "(" ++ renderPred p ++ ")"

exprPrio :: JPExpr -> Int
exprPrio e = case e of
  JPBin o _ _ | o `elem` ["+", "-"] -> 3
  JPBin _ _ _ -> 4
  JPUn _ _ -> 5
  _ -> 6

predPrio :: JPPred -> Int
predPrio p = case p of
  POr _ _ -> 0
  PAnd _ _ -> 1
  PCmp {} -> 2
  PStarts {} -> 2
  _ -> 6

isOperator :: JPExpr -> Bool
isOperator e = case e of
  JPBin {} -> True
  JPUn {} -> True
  _ -> False

-- | An operand under a parent of the given priority: bracketed when it binds no tighter.
operand :: Int -> JPExpr -> String
operand parent e = if isOperator e && exprPrio e <= parent then "(" ++ renderExpr e ++ ")" else renderExpr e

renderExpr :: JPExpr -> String
renderExpr e = case e of
  JPRoot -> "$"
  JPCurrent -> "@"
  JPLast -> "last"
  JPVar v -> "$" ++ renderJsonPathString v
  JPLit j -> renderLit j
  JPParen x -> renderExpr x
  JPBin o a b -> operand (exprPrio e) a ++ " " ++ o ++ " " ++ operand (exprPrio e) b
  JPUn o a -> o ++ operand 5 a
  JPPredVal p -> "(" ++ renderPred p ++ ")"
  JPPath b accs ->
    let baseText = case unParen b of
          JPLit (JNumber _) -> "(" ++ renderExpr b ++ ")"
          x | isOperator x -> "(" ++ renderExpr x ++ ")"
          _ -> renderExpr (unParen b)
     in baseText ++ concatMap renderAcc accs

unParen :: JPExpr -> JPExpr
unParen e = case e of
  JPParen x -> unParen x
  _ -> e

renderLit :: Json -> String
renderLit j = case j of
  JNull -> "null"
  JBool True -> "true"
  JBool False -> "false"
  JString s -> renderJsonPathString s
  JNumber d -> decRender d
  _ -> ""

renderAcc :: JPAcc -> String
renderAcc a = case a of
  AMember k -> "." ++ renderJsonPathString k
  AWildMember -> ".*"
  AWildElem -> "[*]"
  AAny lo hi
    | lo == 0 && hi == -1 -> ".**"
    | lo == hi -> ".**{" ++ lvl lo ++ "}"
    | otherwise -> ".**{" ++ lvl lo ++ " to " ++ lvl hi ++ "}"
  ASubs ss -> "[" ++ joinC [renderExpr x ++ maybe "" (\y -> " to " ++ renderExpr y) my | (x, my) <- ss] ++ "]"
  AMethod nm args -> "." ++ nm ++ "(" ++ joinC (map renderLit args) ++ ")"
  AFilter p -> "?(" ++ renderPred p ++ ")"
  where
    lvl n = if n < 0 then "last" else show n
    joinC xs = case xs of
      [] -> ""
      (y : ys) -> y ++ concatMap ("," ++) ys

renderPred :: JPPred -> String
renderPred p = case p of
  POr a b -> sub 0 a ++ " || " ++ sub 0 b
  PAnd a b -> sub 1 a ++ " && " ++ sub 1 b
  PNot x -> "!(" ++ renderPred x ++ ")"
  PCmp o a b -> operand 2 a ++ " " ++ o ++ " " ++ operand 2 b
  PExists e -> "exists (" ++ renderExpr e ++ ")"
  PUnknown x -> "(" ++ renderPred x ++ ") is unknown"
  PStarts a r -> operand 2 a ++ " starts with " ++ either renderJsonPathString (\v -> "$" ++ renderJsonPathString v) r
  PLike a pat flags -> (if isOperator a then "(" ++ renderExpr a ++ ")" else renderExpr a) ++ " like_regex " ++ renderJsonPathString pat ++ (if null flags then "" else " flag " ++ renderJsonPathString flags)
  where
    sub parent x = if predPrio x <= parent then "(" ++ renderPred x ++ ")" else renderPred x

-- | A quoted member key / string, escaped as PostgreSQL's escape_json (§2.1).
renderJsonPathString :: String -> String
renderJsonPathString s = "\"" ++ concatMap esc s ++ "\""
  where
    esc c = case c of
      '"' -> "\\\""
      '\\' -> "\\\\"
      '\b' -> "\\b"
      '\f' -> "\\f"
      '\n' -> "\\n"
      '\r' -> "\\r"
      '\t' -> "\\t"
      _ | ord c < 0x20 -> "\\u00" ++ hex2 (ord c)
        | otherwise -> [c]
    hex2 n = [hexC (n `div` 16), hexC (n `mod` 16)]
    hexC k = "0123456789abcdef" !! k

_unusedJP :: (Int, String)
_unusedJP = (0 .|. (1 .&. 1), show (nub [1 :: Int]))
