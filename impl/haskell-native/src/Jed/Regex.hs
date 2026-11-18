-- | jed's regular expressions (spec/design/regex.md): the RE2-subset parser, the exact
-- pattern → instruction lowering of §3 (the cross-core program contract), and the Pike VM of §4,
-- which charges one regex_step per instruction visited in the epsilon closure and guards once per
-- input position. The jsonpath compile modes of §8d and the gated wrappers / ends runs of §8f ride
-- the same engine.
module Jed.Regex
  ( Mode (..)
  , defaultMode
  , Program (..)
  , Instr (..)
  , compileRegex
  , compileWrapped
  , Wrapper (..)
  , foldPattern
  , foldAscii
  , searchFrom
  , endsRun
  , maxRegexProgram
  ) where

import Control.Monad (foldM, when)
import Data.Array
import Data.Char (isAsciiLower, isAsciiUpper, isDigit, ord, chr)
import Data.IORef
import qualified Data.IntMap.Strict as IM
import qualified Data.IntSet as IS
import Data.List (sortOn)
import Jed.Error
import Jed.Gen.Costs
import Jed.Meter

maxRegexProgram :: Int
maxRegexProgram = 32768

-- | Compile modes (§8d): newline-sensitive negated classes, dot-all, line anchors, quote.
data Mode = Mode {mNlStop :: Bool, mDotAll :: Bool, mLineAnchor :: Bool, mQuote :: Bool}

defaultMode :: Mode
defaultMode = Mode False False False False

data Instr
  = IChar Char
  | IAny
  | IAnyChar
  | IClass Int
  | ISplit Int Int
  | IJmp Int
  | ISave Int
  | IAssertStart
  | IAssertEnd
  | IAssertLineStart
  | IAssertLineEnd
  | IGate
  | IMatch
  deriving (Show)

data Program = Program
  { pInstrs :: Array Int Instr
  , pClasses :: Array Int (Bool, [(Int, Int)])
  , pGroups :: Int -- ^ capturing groups (excluding group 0)
  , pSize :: Int
  }

invalid :: String -> SqlError
invalid d = sqlError "2201B" ("invalid regular expression: " ++ d)

-- AST --------------------------------------------------------------------------------------------

data Re
  = RChar Char
  | RAny
  | RClass Bool [(Int, Int)]
  | RCat [Re]
  | RAlt Re Re
  | RGroup (Maybe Int) Re
  | RStar Bool Re -- ^ greedy?
  | RPlus Bool Re
  | RQuest Bool Re
  | RRep Int (Maybe Int) Bool Re
  | RStart
  | REnd
  | RStrStart
  | RStrEnd

nullable :: Re -> Bool
nullable = \case
  RChar _ -> False
  RAny -> False
  RClass _ _ -> False
  RCat xs -> all nullable xs
  RAlt a b -> nullable a || nullable b
  RGroup _ x -> nullable x
  RStar _ _ -> True
  RPlus _ x -> nullable x
  RQuest _ _ -> True
  RRep n _ _ x -> n == 0 || nullable x
  _ -> True

-- | The case-insensitive pattern fold (§1): literal characters and class members, never the code
-- point after a backslash.
foldPattern :: String -> String
foldPattern = go
  where
    go ('\\' : c : rest) = '\\' : c : go rest
    go (c : rest) = foldAscii c : go rest
    go [] = []

foldAscii :: Char -> Char
foldAscii c = if isAsciiUpper c then chr (ord c + 32) else c

metachars :: String
metachars = ".*+?()[]{}|^$\\"

-- | The parser: returns the AST and the capturing group count.
parse :: Mode -> String -> Either SqlError (Re, Int)
parse mode src0 = do
  let src = if mQuote mode then concatMap (\c -> if c `elem` metachars then ['\\', c] else [c]) src0 else src0
  (re, rest, n) <- alt src 0
  case rest of
    [] -> Right (re, n)
    (')' : _) -> Left (invalid "unbalanced parenthesis")
    _ -> Left (invalid "unbalanced parenthesis")
  where
    alt s n = do
      (a, rest, n1) <- concatP s n
      case rest of
        ('|' : r) -> do
          (b, rest', n2) <- alt r n1
          Right (RAlt a b, rest', n2)
        _ -> Right (a, rest, n1)
    concatP s n = go [] s n
      where
        go acc str k = case str of
          [] -> Right (RCat (reverse acc), str, k)
          ('|' : _) -> Right (RCat (reverse acc), str, k)
          (')' : _) -> Right (RCat (reverse acc), str, k)
          _ -> do
            (atomRe, r1, k1) <- atom str k
            (q, r2) <- quantifiers atomRe r1
            go (q : acc) r2 k1
    atom s k = case s of
      ('(' : '?' : ':' : r) -> do
        (inner, r1, k1) <- alt r k
        case r1 of
          (')' : r2) -> Right (RGroup Nothing inner, r2, k1)
          _ -> Left (invalid "unbalanced parenthesis")
      ('(' : '?' : _) -> Left (invalid "quantifier operand missing")
      ('(' : r) -> do
        let idx = k + 1
        (inner, r1, k1) <- alt r idx
        case r1 of
          (')' : r2) -> Right (RGroup (Just idx) inner, r2, k1)
          _ -> Left (invalid "unbalanced parenthesis")
      ('[' : r) -> do
        (cls, r1) <- classP r
        Right (cls, r1, k)
      ('.' : r) -> Right (if mDotAll mode then RClass True [] else RAny, r, k)
      ('^' : r) -> Right (if mLineAnchor mode then RStart else RStart, r, k)
      ('$' : r) -> Right (REnd, r, k)
      ('\\' : r) -> do
        (e, r1) <- escape False r
        Right (e, r1, k)
      (c : r)
        | c `elem` ("*+?" :: String) -> Left (invalid "quantifier operand missing")
        | c == '{' && isJustRep s -> Left (invalid "quantifier operand missing")
        | otherwise -> Right (RChar c, r, k)
      [] -> Left (invalid "quantifier operand missing")
    isJustRep s = case repCount s of
      Right (Just _) -> True
      _ -> False
    quantifiers re s = case s of
      (c : r) | c `elem` ("*+?" :: String) -> do
        let (lazy, r1) = lazyP r
            q = case c of
              '*' -> RStar (not lazy) re
              '+' -> RPlus (not lazy) re
              _ -> RQuest (not lazy) re
        noMore r1
        Right (q, r1)
      ('{' : _) -> case repCount s of
        Left e -> Left e
        Right Nothing -> Right (re, s)
        Right (Just (n, mx, r)) -> do
          let (lazy, r1) = lazyP r
          noMore r1
          Right (RRep n mx (not lazy) re, r1)
      _ -> Right (re, s)
    noMore r = case r of
      (c : _) | c `elem` ("*+?" :: String) -> Left (invalid "quantifier operand missing")
      ('{' : _) | isJustRep r -> Left (invalid "quantifier operand missing")
      _ -> Right ()
    lazyP r = case r of
      ('?' : r1) -> (True, r1)
      _ -> (False, r)
    -- {n} {n,} {n,m}: Nothing when not a well-formed quantifier (a literal '{')
    repCount s = case s of
      ('{' : r) ->
        let (a, r1) = span isDigit r
         in if null a
              then Right Nothing
              else case r1 of
                ('}' : r2) -> Right (Just (readBig a, Just (readBig a), r2))
                (',' : r2) ->
                  let (b, r3) = span isDigit r2
                   in case r3 of
                        ('}' : r4)
                          | null b -> Right (Just (readBig a, Nothing, r4))
                          | readBig b < readBig a -> Left (invalid "invalid repetition count")
                          | otherwise -> Right (Just (readBig a, Just (readBig b), r4))
                        _ -> Right Nothing
                _ -> Right Nothing
      _ -> Right Nothing
    readBig ds = let v = read (take 9 ds) :: Integer in if length ds > 9 then maxBound else fromInteger v :: Int
    escape inClass r = case r of
      [] -> Left (invalid "trailing backslash")
      (c : rest) -> case c of
        'd' -> Right (RClass False digits, rest)
        'w' -> Right (RClass False wordC, rest)
        's' -> Right (RClass False spaceC, rest)
        'D' -> Right (RClass True digits, rest)
        'W' -> Right (RClass True wordC, rest)
        'S' -> Right (RClass True spaceC, rest)
        'n' -> Right (RChar '\n', rest)
        't' -> Right (RChar '\t', rest)
        'r' -> Right (RChar '\r', rest)
        'f' -> Right (RChar '\f', rest)
        'v' -> Right (RChar '\v', rest)
        'A' | not inClass -> Right (RStrStart, rest)
        'z' | not inClass -> Right (RStrEnd, rest)
        _
          | isAsciiLower c || isAsciiUpper c || isDigit c -> Left (invalid ("invalid escape \\" ++ [c]))
          | otherwise -> Right (RChar c, rest)
    digits = [(48, 57)]
    wordC = [(48, 57), (65, 90), (95, 95), (97, 122)]
    spaceC = [(9, 13), (32, 32)]
    classP r0 = do
      let (neg, r1) = case r0 of
            ('^' : x) -> (True, x)
            _ -> (False, r0)
      -- a `]` right after `[` or `[^` is a literal member (the SIMILAR translation relies on it)
      (items, rest) <- case r1 of
        (']' : r2) -> do
          (is, rest') <- members r2 False []
          Right ([(93, 93)] : is, rest')
        _ -> members r1 True []
      let ranges0 = concat items
          ranges1 = if neg && mNlStop mode then (10, 10) : ranges0 else ranges0
      Right (RClass neg (normalize ranges1), rest)
    -- each member contributes positive ranges; a negated predefined escape contributes its complement
    members s first acc = case s of
      [] -> Left (invalid "unbalanced bracket expression")
      (']' : rest) -> Right (reverse acc, rest)
      ('[' : c : _) | c `elem` (":.=" :: String) -> Left (invalid "unbalanced bracket expression")
      _ -> do
        (lo, r1) <- single s
        case lo of
          Left rs -> members r1 False (rs : acc)
          Right a -> case r1 of
            ('-' : r2@(c2 : _))
              | c2 /= ']' -> do
                  (hi, r3) <- single r2
                  case hi of
                    Right b
                      | ord b < ord a -> Left (invalid "invalid character range")
                      | otherwise -> members r3 False ([(ord a, ord b)] : acc)
                    Left _ -> Left (invalid "invalid character range")
            _ -> members r1 False ([(ord a, ord a)] : acc)
      where
        _ = first
    single s = case s of
      ('\\' : r) -> do
        (e, r1) <- escape True r
        case e of
          RChar c -> Right (Right c, r1)
          RClass False rs -> Right (Left rs, r1)
          RClass True rs -> Right (Left (complement rs), r1)
          _ -> Left (invalid "invalid escape")
      (c : r) -> Right (Right c, r)
      [] -> Left (invalid "unbalanced bracket expression")
    complement rs =
      let sorted = normalize rs
          go prev [] = [(prev, 0x10FFFF) | prev <= 0x10FFFF]
          go prev ((a, b) : xs) = [(prev, a - 1) | a > prev] ++ go (b + 1) xs
       in go 0 sorted

normalize :: [(Int, Int)] -> [(Int, Int)]
normalize rs = merge (sortOn fst rs)
  where
    merge ((a, b) : (c, d) : rest)
      | c <= b + 1 = merge ((a, max b d) : rest)
      | otherwise = (a, b) : merge ((c, d) : rest)
    merge xs = xs

-- Emission (§3.3) -------------------------------------------------------------------------------------

data Emit = Emit {eInstrs :: [Instr], eClasses :: [(Bool, [(Int, Int)])]}

-- | Emit one node at pc; the class list grows in emission order. Returns the node's
-- instructions (reversed accumulation is avoided: lists are concatenated in order).
emit :: Mode -> Int -> Int -> Re -> Either SqlError ([Instr], [(Bool, [(Int, Int)])])
emit mode pc0 cls0 re = go pc0 cls0 re
  where
    go pc cls node = case node of
      RChar c -> Right ([IChar c], [])
      RAny -> Right ([IAny], [])
      RClass n rs -> Right ([IClass cls], [(n, rs)])
      RCat xs -> foldM (\(is, cs) x -> do
                          (is', cs') <- go (pc + length is) (cls + length cs) x
                          pure (is ++ is', cs ++ cs')) ([], []) xs
      RAlt a b -> do
        (ia, ca) <- go (pc + 1) cls a
        let ly = pc + 1 + length ia + 1
        (ib, cb) <- go ly (cls + length ca) b
        let end = ly + length ib
        Right ([ISplit (pc + 1) ly] ++ ia ++ [IJmp end] ++ ib, ca ++ cb)
      RGroup Nothing x -> go pc cls x
      RGroup (Just i) x -> do
        (ix, cx) <- go (pc + 1) cls x
        Right ([ISave (2 * i)] ++ ix ++ [ISave (2 * i + 1)], cx)
      RStart -> Right ([if mLineAnchor mode then IAssertLineStart else IAssertStart], [])
      REnd -> Right ([if mLineAnchor mode then IAssertLineEnd else IAssertEnd], [])
      RStrStart -> Right ([IAssertStart], [])
      RStrEnd -> Right ([IAssertEnd], [])
      RStar greedy x
        | nullable x -> go pc cls (RQuest greedy (RPlus greedy x))
        | otherwise -> do
            (ix, cx) <- go (pc + 1) cls x
            let l3 = pc + 1 + length ix + 1
                split = if greedy then ISplit (pc + 1) l3 else ISplit l3 (pc + 1)
            Right ([split] ++ ix ++ [IJmp pc], cx)
      RPlus greedy x -> do
        (ix, cx) <- go pc cls x
        let l3 = pc + length ix + 1
            split = if greedy then ISplit pc l3 else ISplit l3 pc
        Right (ix ++ [split], cx)
      RQuest greedy x -> do
        (ix, cx) <- go (pc + 1) cls x
        let l2 = pc + 1 + length ix
            split = if greedy then ISplit (pc + 1) l2 else ISplit l2 (pc + 1)
        Right ([split] ++ ix, cx)
      RRep n mx greedy x -> do
        -- projective size check before unrolling
        (probe, _) <- go pc cls x
        let unit = length probe
            copies = case mx of
              Just m -> m
              Nothing -> n + 1
        when (toInteger unit * toInteger copies + toInteger pc > toInteger maxRegexProgram) $ Left (sqlError "54001" "regular expression is too complex")
        let mandatory = replicate n x
            tailParts = case mx of
              Nothing -> [RStar greedy x]
              Just m -> replicate (m - n) (RQuest greedy x)
        go pc cls (RCat (mandatory ++ tailParts))
    _ = mode

data Wrapper = WrapPlain | WrapLeftGate | WrapRightGate

-- | Compile a pattern under a mode with the §3.2 wrapper.
compileRegex :: Mode -> String -> Either SqlError Program
compileRegex mode src = compileWrapped WrapPlain mode src

compileWrapped :: Wrapper -> Mode -> String -> Either SqlError Program
compileWrapped wrapper mode src = do
  (re, ngroups) <- parse mode src
  let prefix = case wrapper of
        WrapPlain -> [ISplit 3 1, IAnyChar, IJmp 0]
        WrapLeftGate -> [ISplit 3 1, IAnyChar, IJmp 0, IGate]
        WrapRightGate -> [ISplit 1 3, IAnyChar, IJmp 0, IGate]
      start = length prefix + 1
  (body, classes) <- emit mode start 0 re
  let instrs = prefix ++ [ISave 0] ++ body ++ [ISave 1, IMatch]
      n = length instrs
  when (n > maxRegexProgram) $ Left (sqlError "54001" "regular expression is too complex")
  Right
    Program
      { pInstrs = listArray (0, n - 1) instrs
      , pClasses = listArray (0, length classes - 1) classes
      , pGroups = ngroups
      , pSize = n
      }

-- The Pike VM (§4) --------------------------------------------------------------------------------------

type Slots = IM.IntMap Int

classAdmits :: Program -> Int -> Char -> Bool
classAdmits p k c =
  let (neg, rs) = pClasses p ! k
      o = ord c
      inR = any (\(a, b) -> o >= a && o <= b) rs
   in if neg then not inR else inR

-- | The epsilon closure from one thread at sp: visited pcs are deduped, each newly visited
-- instruction charges one regex_step; parked consuming/Match threads come back in priority order.
closure :: Meter -> Program -> Array Int Char -> Int -> IS.IntSet -> IORef IS.IntSet -> Int -> Slots -> Int -> IO [(Int, Slots)]
closure m p input len gate visitedRef pc0 slots0 sp = go [(pc0, slots0)] []
  where
    go [] acc = pure (reverse acc)
    go ((pc, sl) : stack) acc = do
      vis <- readIORef visitedRef
      if IS.member pc vis
        then go stack acc
        else do
          writeIORef visitedRef (IS.insert pc vis)
          charge m costRegexStep
          case pInstrs p ! pc of
            IJmp x -> go ((x, sl) : stack) acc
            ISplit x y -> go ((x, sl) : (y, sl) : stack) acc
            ISave n -> go ((pc + 1, IM.insert n sp sl) : stack) acc
            IAssertStart -> go (if sp == 0 then (pc + 1, sl) : stack else stack) acc
            IAssertEnd -> go (if sp == len then (pc + 1, sl) : stack else stack) acc
            IAssertLineStart -> go (if sp == 0 || input ! (sp - 1) == '\n' then (pc + 1, sl) : stack else stack) acc
            IAssertLineEnd -> go (if sp == len || input ! sp == '\n' then (pc + 1, sl) : stack else stack) acc
            IGate -> go (if IS.member sp gate then (pc + 1, sl) : stack else stack) acc
            _ -> go stack ((pc, sl) : acc)

-- | Run the VM from code-point position `start`; the best (leftmost-first) match's slots, or
-- Nothing.
searchFrom :: Meter -> Program -> Array Int Char -> Int -> Int -> IS.IntSet -> IO (Maybe Slots)
searchFrom m p input len start gate = do
  (res, _) <- runVm m p input len start gate False
  pure res

-- | An ends run (§8f.3): every position a thread reaches Match, without stopping the run.
endsRun :: Meter -> Program -> Array Int Char -> Int -> IS.IntSet -> IO IS.IntSet
endsRun m p input len gate = do
  (_, ends) <- runVm m p input len 0 gate True
  pure ends

runVm :: Meter -> Program -> Array Int Char -> Int -> Int -> IS.IntSet -> Bool -> IO (Maybe Slots, IS.IntSet)
runVm m p input len start gate collectEnds = do
  vis0 <- newIORef IS.empty
  clist0 <- closure m p input len gate vis0 0 IM.empty start
  loop start clist0 Nothing IS.empty
  where
    loop sp clist matched ends = do
      visRef <- newIORef IS.empty
      let step [] nl mt es = pure (reverse nl, mt, es)
          step ((pc, sl) : rest) nl mt es = case pInstrs p ! pc of
            IMatch
              | collectEnds -> step rest nl mt (IS.insert sp es)
              | otherwise -> pure (reverse nl, Just sl, es)
            instr -> do
              let consumes = sp < len && case instr of
                    IChar c -> input ! sp == c
                    IAny -> input ! sp /= '\n'
                    IAnyChar -> True
                    IClass k -> classAdmits p k (input ! sp)
                    _ -> False
              if consumes
                then do
                  ts <- closure m p input len gate visRef (pc + 1) sl (sp + 1)
                  step rest (reverse ts ++ nl) mt es
                else step rest nl mt es
      (nlist, matched', ends') <- step clist [] matched ends
      guard m
      if null nlist || sp >= len then pure (matched', ends') else loop (sp + 1) nlist matched' ends'
