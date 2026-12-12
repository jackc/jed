-- | Handwritten scanner for the shared SQL grammar (spec/grammar/grammar.ebnf, lexical layer).
-- Keywords are ordinary words: a bare word folds to lowercase and the parser decides by position.
module Jed.Lexer
  ( Token (..)
  , Kind (..)
  , scan
  , operatorSymbol
  , isGenericOp
  , isSym
  , isWord
  ) where

import Data.Bits ((.&.))
import Data.Char (chr, digitToInt, isAsciiLower, isAsciiUpper, isDigit, isHexDigit, ord, toLower)
import Jed.Error
import Jed.Utf8 (utf8Length)

data Kind = TEnd | TWord | TName | TInteger | TDecimal | TString | TSym | TParam
  deriving (Eq, Show)

data Token = Token
  { tKind :: !Kind
  , tText :: String -- ^ folded word / exact name / literal body / symbol / digits
  , tPos :: !Int -- ^ 0-based character offset of the token start
  }
  deriving (Show)

isSym :: String -> Token -> Bool
isSym s t = tKind t == TSym && tText t == s

isWord :: String -> Token -> Bool
isWord s t = tKind t == TWord && tText t == s

-- | Scan the whole statement. The final token is always 'TEnd'.
scan :: String -> Result [Token]
scan = go 0
  where
    go pos s = do
      (pos', s') <- trivia pos s
      case s' of
        [] -> Right [Token TEnd "" pos']
        _ -> do
          (tok, pos'', rest) <- next pos' s'
          (tok :) <$> go pos'' rest

trivia :: Int -> String -> Result (Int, String)
trivia pos s = case s of
  (c : r) | isSpace c -> trivia (pos + 1) r
  ('-' : '-' : r) -> let (skipped, rest) = break (\c -> c == '\n' || c == '\r') r in trivia (pos + 2 + length skipped) rest
  ('/' : '*' : r) -> block (1 :: Int) (pos + 2) r
  _ -> Right (pos, s)
  where
    block 0 p r = trivia p r
    block n p r = case r of
      [] -> Left (syntaxError "unterminated /* comment")
      ('/' : '*' : r') -> block (n + 1) (p + 2) r'
      ('*' : '/' : r') -> block (n - 1) (p + 2) r'
      (_ : r') -> block n (p + 1) r'

isSpace :: Char -> Bool
isSpace c = c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'

isLetter :: Char -> Bool
isLetter c = isAsciiLower c || isAsciiUpper c || c == '_'

identChar :: Char -> Bool
identChar c = isLetter c || isDigit c || c == '$' || ord c >= 128

-- grammar.md §4: the parser gives ranked symbols their own precedence.
operatorChar :: Char -> Bool
operatorChar c = c `elem` ("~!@#^&|`?+-*/%<>=" :: String)

isGenericOp :: Token -> Bool
isGenericOp (Token TSym op@(c : _) _) =
  operatorChar c && op `notElem` ["+", "-", "*", "/", "%", "^", "=", "<>", "<", ">", "<=", ">=", "=>"]
isGenericOp _ = False

-- Stop at comments. Remember the last position that would survive stripping
-- trailing signs, so a long run needs no allocation or repeated rescans.
operatorSymbol :: String -> Bool
operatorSymbol s = s /= "=>" && not (null s) && length s <= 63 && operatorLength s == length s

operatorLength :: String -> Int
operatorLength = go 0 0 False
  where
    go _ end _ ('-' : '-' : _) = end
    go _ end _ ('/' : '*' : _) = end
    go n end keep (c : rest) | operatorChar c =
      let keep' = keep || c `elem` ("~!@#^&|`?%" :: String)
          end' = if n == 0 || keep' || (c /= '+' && c /= '-') then n + 1 else end
       in end' `seq` go (n + 1) end' keep' rest
    go _ end _ _ = end

next :: Int -> String -> Result (Token, Int, String)
next pos s = case s of
  (u : '&' : q : _) | (u == 'U' || u == 'u') && (q == '\'' || q == '"') -> unicodeToken pos (drop 2 s) q
  (c : r)
    | isDigit c -> number pos s
    | c == '.', (d : _) <- r, isDigit d -> number pos s
  (e : '\'' : r) | e == 'e' || e == 'E' -> do
    (body, n, rest) <- quoted '\'' True r
    Right (Token TString body pos, pos + 2 + n, rest)
  ('\'' : r) -> do
    (body, n, rest) <- quoted '\'' False r
    Right (Token TString body pos, pos + 1 + n, rest)
  ('"' : r) -> do
    (body, n, rest) <- quoted '"' False r
    nm <- checkName body
    Right (Token TName nm pos, pos + 1 + n, rest)
  ('$' : r) -> dollar pos r
  (c : _)
    | isLetter c ->
        let (w, rest) = span (\x -> isLetter x || isDigit x || x == '$') s
         in do
              nm <- checkName w
              Right (Token TWord (map foldAscii nm) pos, pos + length w, rest)
  (':' : ':' : rest) -> Right (Token TSym "::" pos, pos + 2, rest)
  (c : _) | operatorChar c ->
    let n = operatorLength s
        sym = take n s
     in if n > 63 then Left (syntaxError "operator too long")
          else Right (Token TSym (if sym == "!=" then "<>" else sym) pos, pos + n, drop n s)
  (c : rest) | c `elem` ("()[],;.:" :: String) -> Right (Token TSym [c] pos, pos + 1, rest)
  _ -> Left (syntaxError ("syntax error at or near position " ++ show (pos + 1)))

foldAscii :: Char -> Char
foldAscii c = if isAsciiUpper c then toLower c else c

checkName :: String -> Result String
checkName nm
  | null nm = Left (syntaxError "zero-length delimited identifier")
  | utf8Length nm > 63 = Left (sqlError "42622" "identifier exceeds 63 bytes")
  | otherwise = Right nm

-- | Body of a quoted token after the opening quote: (decoded, chars consumed incl. closing quote, rest).
quoted :: Char -> Bool -> String -> Result (String, Int, String)
quoted q escapes = go [] 0
  where
    go acc n r = case r of
      [] -> Left (syntaxError "unterminated quoted string")
      (c : c2 : r') | c == q && c2 == q -> go (q : acc) (n + 2) r'
      (c : r') | c == q -> Right (reverse acc, n + 1, r')
      ('\\' : r') | escapes -> case r' of
        [] -> Left (syntaxError "unterminated quoted string")
        (x : r'') ->
          let out = case x of
                'b' -> '\b'
                'f' -> '\f'
                'n' -> '\n'
                'r' -> '\r'
                't' -> '\t'
                _ -> x
           in go (out : acc) (n + 2) r''
      (c : r') -> go (c : acc) (n + 1) r'

dollar :: Int -> String -> Result (Token, Int, String)
dollar pos r = case r of
  (d : _) | isDigit d ->
    let (digits, rest) = span isDigit r
     in if head digits == '0' || length digits > 5 || (read digits :: Int) > 65535
          then Left (syntaxError "parameter index must be between 1 and 65535")
          else
            if not (null rest) && identChar (head rest)
              then Left (syntaxError "trailing junk after parameter")
              else Right (Token TParam digits pos, pos + 1 + length digits, rest)
  _ ->
    let (tag, rest) = span (\c -> isLetter c || isDigit c) r
     in case rest of
          ('$' : body) | null tag || isLetter (head tag) ->
            let delim = "$" ++ tag ++ "$"
             in case breakOn delim body of
                  Nothing -> Left (syntaxError "unterminated dollar-quoted string")
                  Just (inside, after) -> Right (Token TString inside pos, pos + 1 + length tag + 1 + length inside + length delim, after)
          _ -> Left (syntaxError "syntax error at or near \"$\"")

breakOn :: String -> String -> Maybe (String, String)
breakOn delim = go []
  where
    go acc s
      | take (length delim) s == delim = Just (reverse acc, drop (length delim) s)
      | otherwise = case s of
          [] -> Nothing
          (c : r) -> go (c : acc) r

magnitude :: String -> Kind
magnitude ds
  | length ds > 19 || (length ds == 19 && ds > "9223372036854775808") = TDecimal
  | otherwise = TInteger

number :: Int -> String -> Result (Token, Int, String)
number pos s = case s of
  ('0' : p : r) | p `elem` ("xXoObB" :: String) -> do
    let radix = if p `elem` ("xX" :: String) then 16 else if p `elem` ("oO" :: String) then 8 else 2 :: Int
        r1 = case r of ('_' : x) -> x; _ -> r
        lead = length r - length r1
    (ds, rest) <- digitsRun radix True r1
    case rest of
      (c : _) | identChar c -> Left (syntaxError (radixName radix))
      _ -> do
        let v = foldl (\a c -> a * toInteger radix + toInteger (digitToInt c)) 0 ds
        Right (Token (magnitude (show v)) (show v) pos, pos + 2 + lead + consumedLen r1 rest, rest)
  _ -> do
    (intDs, r1) <- if take 1 s == "." then Right ("", s) else digitsRun 10 True s
    (fracPart, r2) <- case r1 of
      ('.' : '.' : _) -> Right (Nothing, r1) -- `1..` throwback
      ('.' : rest) -> do
        (fd, rest') <- digitsRun 10 False rest
        Right (Just fd, rest')
      _ -> Right (Nothing, r1)
    (expPart, r3) <- case r2 of
      (e : rest) | e == 'e' || e == 'E' -> do
        let (sign, rest1) = case rest of
              ('+' : x) -> ("", x)
              ('-' : x) -> ("-", x)
              _ -> ("", rest)
        case rest1 of
          (d : _) | isDigit d -> do
            (ed, rest2) <- digitsRun 10 True rest1
            Right (Just (sign ++ ed), rest2)
          _ -> Left (syntaxError "trailing junk after numeric literal")
      _ -> Right (Nothing, r2)
    case r3 of
      (c : _) | identChar c -> Left (syntaxError "trailing junk after numeric literal")
      _ -> pure ()
    let n = length s - length r3
    case (fracPart, expPart) of
      (Nothing, Nothing) -> let ds = stripZeros intDs in Right (Token (magnitude ds) ds pos, pos + n, r3)
      _ ->
        let txt = intDs ++ maybe "" ('.' :) fracPart ++ maybe "" ('e' :) expPart
         in Right (Token TDecimal txt pos, pos + n, r3)
  where
    consumedLen a b = length a - length b
    radixName 16 = "invalid hexadecimal integer"
    radixName 8 = "invalid octal integer"
    radixName _ = "invalid binary integer"
    stripZeros ds = case dropWhile (== '0') ds of [] -> "0"; x -> x

-- | A digit run with single '_' separators between digits; the separators are dropped.
digitsRun :: Int -> Bool -> String -> Result (String, String)
digitsRun radix required = go []
  where
    ok c = ord c < 128 && isHexDigit c && digitToInt c < radix
    go acc r = case r of
      (c : '_' : r') | ok c -> case r' of
        (d : _) | ok d -> go (c : acc) r'
        _ -> Left (syntaxError "trailing junk after numeric literal")
      (c : r') | ok c -> go (c : acc) r'
      _ ->
        if required && null acc
          then Left (syntaxError (if radix == 10 then "trailing junk after numeric literal" else "invalid integer"))
          else Right (reverse acc, r)

unicodeToken :: Int -> String -> Char -> Result (Token, Int, String)
unicodeToken pos s q = do
  (raw, n, rest0) <- quoted q False (drop 1 s)
  if q == '"' && null raw then Left (syntaxError "zero-length delimited identifier") else pure ()
  let consumed0 = 2 + 1 + n
  (esc, consumed, rest) <- uescape consumed0 rest0
  decoded <- unicodeDecode esc raw
  if q == '"'
    then do
      nm <- checkName decoded
      Right (Token TName nm pos, pos + consumed, rest)
    else Right (Token TString decoded pos, pos + consumed, rest)
  where
    uescape c r = case trivia 0 r of
      Right (skip, r1) ->
        let (w, r2) = span (\x -> isLetter x || isDigit x) r1
         in if map toLower w == "uescape"
              then case trivia 0 r2 of
                Right (skip2, '\'' : r3) -> do
                  (body, m, r4) <- quoted '\'' False r3
                  case body of
                    [e]
                      | ord e < 128 && not (isHexDigit e) && e `notElem` ("+'\"" :: String) && not (isSpace e) ->
                          Right (e, c + skip + length w + skip2 + 1 + m, r4)
                    _ -> Left (syntaxError "invalid Unicode escape character")
                _ -> Left (syntaxError "UESCAPE must be followed by a simple string literal")
              else Right ('\\', c, r)
      Left e -> Left e

unicodeDecode :: Char -> String -> Result String
unicodeDecode esc = go Nothing []
  where
    go pending acc r = case r of
      [] -> case pending of
        Just _ -> Left (syntaxError "invalid Unicode surrogate pair")
        Nothing -> Right (reverse acc)
      (c : r')
        | c /= esc -> case pending of
            Just _ -> Left (syntaxError "invalid Unicode surrogate pair")
            Nothing -> go Nothing (c : acc) r'
        | otherwise -> case r' of
            (c2 : r'') | c2 == esc -> case pending of
              Just _ -> Left (syntaxError "invalid Unicode surrogate pair")
              Nothing -> go Nothing (esc : acc) r''
            _ -> do
              let (count, body) = case r' of ('+' : b) -> (6, b); _ -> (4, r')
                  hex = take count body
              if length hex /= count || not (all (\x -> ord x < 128 && isHexDigit x) hex)
                then Left (syntaxError "invalid Unicode escape")
                else pure ()
              let cp = foldl (\a x -> a * 16 + digitToInt x) 0 hex
                  rest = drop count body
              if cp == 0 || cp > 0x10ffff then Left (syntaxError "invalid Unicode escape value") else pure ()
              case pending of
                Just hi ->
                  if cp < 0xdc00 || cp > 0xdfff
                    then Left (syntaxError "invalid Unicode surrogate pair")
                    else go Nothing (chr (0x10000 + ((hi - 0xd800) * 0x400) + (cp - 0xdc00)) : acc) rest
                Nothing
                  | cp >= 0xd800 && cp <= 0xdbff -> go (Just cp) acc rest
                  | cp >= 0xdc00 && cp <= 0xdfff -> Left (syntaxError "invalid Unicode surrogate pair")
                  | otherwise -> go Nothing (chr cp : acc) rest

_unused :: Int -> Int
_unused = (.&. 1)
