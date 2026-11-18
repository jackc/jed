-- | The number half of the formatting functions (spec/design/formatting.md §6–§7): PostgreSQL 18's
-- NUMDesc_prepare, NUM_processor and the per-type to_char preparers, transcribed byte for byte.
-- Byte strings are Strings of byte Chars, as in Jed.Formatting.
module Jed.FormattingNum
  ( toCharInt
  , toCharDecimal
  , toCharFloat
  , toNumberText
  ) where

import Control.Monad (unless, when)
import Control.Monad.State.Strict (State, execState, get, gets, modify', runState)
import Data.Bits (complement, (.&.), (.|.))
import Data.Char (chr, ord)
import Data.Int (Int64)
import Data.List (isPrefixOf)
import Jed.Decimal
import Jed.Error
import Jed.Formatting
import Jed.Gen.Formatting

-- NUMDesc ------------------------------------------------------------------------------------------

data NumDesc = NumDesc {ndPre, ndPost, ndLsign, ndFlag, ndPreLsignNum, ndMulti, ndZeroStart, ndZeroEnd :: !Int}

emptyDesc :: NumDesc
emptyDesc = NumDesc 0 0 0 0 0 0 0 0

fDecimal, fLDecimal, fZero, fBlank, fFillmode, fLsign, fBracket, fMinus, fPlus, fRoman, fMulti, fPlusPost, fMinusPost, fEEEE :: Int
fDecimal = 2
fLDecimal = 4
fZero = 8
fBlank = 16
fFillmode = 32
fLsign = 64
fBracket = 128
fMinus = 256
fPlus = 512
fRoman = 1024
fMulti = 2048
fPlusPost = 4096
fMinusPost = 8192
fEEEE = 16384

has :: NumDesc -> Int -> Bool
has n f = ndFlag n .&. f /= 0

addF :: Int -> NumDesc -> NumDesc
addF f n = n {ndFlag = ndFlag n .|. f}

syntaxE :: String -> Result a
syntaxE = Left . sqlError "42601"

-- | NUMDesc_prepare for one pattern id.
prepare :: NumDesc -> String -> Result NumDesc
prepare n0 i = do
  when (has n0 fEEEE && i /= "E") $ syntaxE "\"EEEE\" must be the last pattern used"
  n <- case i of
    "9"
      | has n0 fBracket -> syntaxE "\"9\" must be ahead of \"PR\""
      | has n0 fMulti -> Right n0 {ndMulti = ndMulti n0 + 1}
      | has n0 fDecimal -> Right n0 {ndPost = ndPost n0 + 1}
      | otherwise -> Right n0 {ndPre = ndPre n0 + 1}
    "0"
      | has n0 fBracket -> syntaxE "\"0\" must be ahead of \"PR\""
      | otherwise -> do
          let a = if not (has n0 fZero) && not (has n0 fDecimal) then (addF fZero n0) {ndZeroStart = ndPre n0 + 1} else n0
              b = if not (has a fDecimal) then a {ndPre = ndPre a + 1} else a {ndPost = ndPost a + 1}
          Right b {ndZeroEnd = ndPre b + ndPost b}
    "B" -> Right (if ndPre n0 == 0 && ndPost n0 == 0 && not (has n0 fZero) then addF fBlank n0 else n0)
    _ | i `elem` ["D", "DEC"] -> do
          let a = if i == "D" then addF fLDecimal n0 else n0
          when (has a fDecimal) $ syntaxE "multiple decimal points"
          when (has a fMulti) $ syntaxE "cannot use \"V\" and decimal point together"
          Right (addF fDecimal a)
    "FM" -> Right (addF fFillmode n0)
    "S"
      | has n0 fLsign -> syntaxE "cannot use \"S\" twice"
      | has n0 fPlus || has n0 fMinus || has n0 fBracket -> syntaxE "cannot use \"S\" and \"PL\"/\"MI\"/\"SG\"/\"PR\" together"
      | not (has n0 fDecimal) -> Right (addF fLsign n0) {ndLsign = -1, ndPreLsignNum = ndPre n0}
      | ndLsign n0 == 0 -> Right (addF fLsign n0) {ndLsign = 1}
      | otherwise -> Right n0
    "MI"
      | has n0 fLsign -> syntaxE "cannot use \"S\" and \"MI\" together"
      | otherwise -> Right (addF (fMinus .|. (if has n0 fDecimal then fMinusPost else 0)) n0)
    "PL"
      | has n0 fLsign -> syntaxE "cannot use \"S\" and \"PL\" together"
      | otherwise -> Right (addF (fPlus .|. (if has n0 fDecimal then fPlusPost else 0)) n0)
    "SG"
      | has n0 fLsign -> syntaxE "cannot use \"S\" and \"SG\" together"
      | otherwise -> Right (addF (fMinus .|. fPlus) n0)
    "PR"
      | has n0 fLsign || has n0 fPlus || has n0 fMinus -> syntaxE "cannot use \"PR\" and \"S\"/\"PL\"/\"MI\"/\"SG\" together"
      | otherwise -> Right (addF fBracket n0)
    _ | i `elem` ["RN", "rn"] -> if has n0 fRoman then syntaxE "cannot use \"RN\" twice" else Right (addF fRoman n0)
    "V" -> if has n0 fDecimal then syntaxE "cannot use \"V\" and decimal point together" else Right (addF fMulti n0)
    "E"
      | has n0 fEEEE -> syntaxE "cannot use \"EEEE\" twice"
      | any (has n0) [fBlank, fFillmode, fLsign, fBracket, fMinus, fPlus, fRoman, fMulti] -> syntaxE "\"EEEE\" is incompatible with other formats"
      | otherwise -> Right (addF fEEEE n0)
    _ -> Right n0
  when (has n fRoman && ndFlag n .&. complement (fRoman .|. fFillmode) /= 0) $ syntaxE "\"RN\" is incompatible with other formats"
  Right n

-- NUMProc ------------------------------------------------------------------------------------------

data NP = NP
  { npToChar :: Bool
  , npNum :: NumDesc
  , npSign :: Char
  , npSignWrote :: Bool
  , npNumCount :: Int
  , npNumIn :: Bool
  , npNumCurr :: Int
  , npOutPre :: Int
  , npReadDec :: Bool
  , npReadPost :: Int
  , npReadPre :: Int
  , npNumber :: String
  , npNumberP :: Int
  , npInout :: String
  , npInoutP :: Int
  , npOut :: [String] -- ^ reversed chunks
  , npLastRel :: Int
  }

type P = State NP

emit :: String -> P ()
emit s = modify' (\np -> np {npOut = s : npOut np})

at :: NP -> Int -> Char
at np i = if i >= 0 && i < length (npNumber np) then npNumber np !! i else '\0'

inC :: NP -> Int -> Char
inC np i = if i >= 0 && i < length (npInout np) then npInout np !! i else '\0'

overload :: NP -> Bool
overload np = npInoutP np >= length (npInout np)

amount :: NP -> Int -> Bool
amount np s = npInoutP np <= length (npInout np) - s

hasPrefixIn :: NP -> String -> Bool
hasPrefixIn np p = amount np (length p) && p `isPrefixOf` drop (npInoutP np) (npInout np)

isPredecSpace :: NP -> Bool
isPredecSpace np = let n = npNum np in not (has n fZero) && npNumberP np == 0 && at np 0 == '0' && ndPost n /= 0

lastRelIsPoint :: NP -> Bool
lastRelIsPoint np = npLastRel np >= 0 && at np (npLastRel np) == '.'

signSymbol :: Char -> String
signSymbol c = if c == '-' then "-" else "+"

isDigitB :: Char -> Bool
isDigitB c = c >= '0' && c <= '9'

-- | NUM_numpart_to_char.
numpartToChar :: String -> P ()
numpartToChar i = do
  np0 <- get
  let n = npNum np0
      fill = has n fFillmode
  unless (has n fRoman) $ do
    modify' (\np -> np {npNumIn = False})
    np <- get
    when
      ( not (npSignWrote np)
          && (npNumCurr np >= npOutPre np || (has n fZero && ndZeroStart n == npNumCurr np))
          && (not (isPredecSpace np) || lastRelIsPoint np)
      )
      $ if has n fLsign
        then when (ndLsign n == -1) $ emit (signSymbol (npSign np)) >> modify' (\x -> x {npSignWrote = True})
        else
          if has n fBracket
            then emit (if npSign np == '+' then " " else "<") >> modify' (\x -> x {npSignWrote = True})
            else
              if npSign np == '+'
                then (unless fill (emit " ")) >> modify' (\x -> x {npSignWrote = True})
                else when (npSign np == '-') $ emit "-" >> modify' (\x -> x {npSignWrote = True})
    when (i `elem` ["9", "0", "D", "DEC"]) $ do
      np1 <- get
      let cur = npNumCurr np1
      if cur < npOutPre np1 && (ndZeroStart n > cur || not (has n fZero))
        then unless fill (emit " ")
        else
          if has n fZero && cur < npOutPre np1 && ndZeroStart n <= cur
            then emit "0" >> modify' (\x -> x {npNumIn = True})
            else do
              let c = at np1 (npNumberP np1)
              if c == '.'
                then when (not (lastRelIsPoint np1) || fill) (emit ".")
                else
                  if npLastRel np1 >= 0 && npNumberP np1 > npLastRel np1 && i /= "0"
                    then pure ()
                    else
                      if isPredecSpace np1
                        then if not fill then emit " " else when (lastRelIsPoint np1) (emit "0")
                        else emit [c] >> modify' (\x -> x {npNumIn = True})
              when (c /= '\0') $ modify' (\x -> x {npNumberP = npNumberP x + 1})
      np2 <- get
      let end0 = npNumCount np2 + (if npOutPre np2 /= 0 then 1 else 0) + (if has n fDecimal then 1 else 0)
          end = if npLastRel np2 >= 0 && npLastRel np2 == npNumberP np2 then npNumCurr np2 else end0
      when (npNumCurr np2 + 1 == end) $
        if npSignWrote np2 && has n fBracket
          then emit (if npSign np2 == '+' then " " else ">")
          else when (has n fLsign && ndLsign n == 1) $ emit (signSymbol (npSign np2))
    modify' (\x -> x {npNumCurr = npNumCurr x + 1})

setSign :: Char -> P ()
setSign c = modify' (\np -> np {npNumber = c : drop 1 (npNumber np)})

advanceIn :: Int -> P ()
advanceIn k = modify' (\np -> np {npInoutP = npInoutP np + k})

-- | NUM_numpart_from_char.
numpartFromChar :: String -> P ()
numpartFromChar i = do
  np0 <- get
  unless (overload np0) $ do
    when (inC np0 (npInoutP np0) == ' ') (advanceIn 1)
    np1 <- get
    unless (overload np1) $ do
      let n = npNum np1
      when (head (npNumber np1) == ' ' && i `elem` ["0", "9"] && npReadPre np1 + npReadPost np1 == 0) $
        if has n fLsign && ndLsign n == -1
          then
            if hasPrefixIn np1 "-"
              then advanceIn 1 >> setSign '-'
              else when (hasPrefixIn np1 "+") (advanceIn 1 >> setSign '+')
          else do
            let c = inC np1 (npInoutP np1)
            if c == '-' || (has n fBracket && c == '<')
              then setSign '-' >> advanceIn 1
              else when (c == '+') (setSign '+' >> advanceIn 1)
      np2 <- get
      unless (overload np2) $ do
        let c = inC np2 (npInoutP np2)
        isread <-
          if isDigitB c
            then
              if npReadDec np2 && npReadPost np2 == ndPost n
                then pure Nothing
                else do
                  modify' (\x -> x {npNumber = npNumber x ++ [c], npNumberP = npNumberP x + 1, npReadPost = npReadPost x + (if npReadDec x then 1 else 0), npReadPre = npReadPre x + (if npReadDec x then 0 else 1)})
                  pure (Just True)
            else
              if has n fDecimal && not (npReadDec np2) && hasPrefixIn np2 "."
                then do
                  modify' (\x -> x {npNumber = npNumber x ++ ".", npNumberP = npNumberP x + 1, npReadDec = True})
                  pure (Just True)
                else pure (Just False)
        case isread of
          Nothing -> pure ()
          Just rd -> do
            np3 <- get
            unless (overload np3) $
              when (head (npNumber np3) == ' ' && npReadPre np3 + npReadPost np3 > 0) $
                if has n fLsign && rd && npInoutP np3 + 1 < length (npInout np3) && not (isDigitB (inC np3 (npInoutP np3 + 1)))
                  then do
                    let tmp = npInoutP np3
                    advanceIn 1
                    np4 <- get
                    if hasPrefixIn np4 "-"
                      then setSign '-'
                      else when (hasPrefixIn np4 "+") (setSign '+')
                    np5 <- get
                    when (head (npNumber np5) == ' ') $ modify' (\x -> x {npInoutP = tmp})
                  else when (not rd && not (has n fLsign) && (has n fPlus || has n fMinus)) $ do
                    let c3 = inC np3 (npInoutP np3)
                    when (c3 == '-' || c3 == '+') (setSign c3)

mblenAt :: String -> Int -> Int
mblenAt s i =
  let rest = drop i s
   in case rest of
        [] -> 0
        (c : _) ->
          let o = ord c
              n
                | o < 0x80 = 1
                | o .&. 0xE0 == 0xC0 = 2
                | o .&. 0xF0 == 0xE0 = 3
                | o .&. 0xF8 == 0xF0 = 4
                | otherwise = 1
           in min n (length rest)

eatNonData :: Int -> P ()
eatNonData k = when (k > 0) $ do
  np <- get
  unless (overload np || inC np (npInoutP np) `elem` ("0123456789.,+-" :: String)) $ do
    advanceIn (mblenAt (npInout np) (npInoutP np))
    eatNonData (k - 1)

romanVal :: Char -> Int
romanVal c = case c of
  'I' -> 1
  'V' -> 5
  'X' -> 10
  'L' -> 50
  'C' -> 100
  'D' -> 500
  'M' -> 1000
  _ -> 0

-- | roman_to_int: 1..3999 in standard form, or -1.
romanToInt :: P Int
romanToInt = do
  let skipSp = do
        np <- get
        when (not (overload np) && inC np (npInoutP np) `elem` (" \t\n\v\f\r" :: String)) (advanceIn 1 >> skipSp)
  skipSp
  let collect acc = do
        np <- get
        if length acc >= 15 || overload np
          then pure (reverse acc)
          else do
            let c0 = inC np (npInoutP np)
                c = if c0 >= 'a' && c0 <= 'z' then chr (ord c0 - 32) else c0
            if romanVal c == 0 then pure (reverse acc) else advanceIn 1 >> collect (c : acc)
  chars <- collect []
  pure (if null chars then -1 else evalRoman chars)

evalRoman :: String -> Int
evalRoman chars = go 0 0 1 (0 :: Int) (0 :: Int) (0 :: Int) False 0
  where
    vals = map romanVal chars
    n = length chars
    validSub cur next = (cur == 'I' && next `elem` ("VX" :: String)) || (cur == 'X' && next `elem` ("LC" :: String)) || (cur == 'C' && next `elem` ("DM" :: String))
    bump c (v, l, d) = case c of
      'V' -> (v + 1, l, d)
      'L' -> (v, l + 1, d)
      'D' -> (v, l, d + 1)
      _ -> (v, l, d)
    go i result repeat' vc lc dc sub lastSub
      | i >= n = result
      | otherwise =
          let cur = chars !! i
              cv = vals !! i
           in if (sub && cv >= lastSub) || (vc /= 0 && cv >= 5) || (lc /= 0 && cv >= 50) || (dc /= 0 && cv >= 500)
                then -1
                else
                  let (vc1, lc1, dc1) = bump cur (vc, lc, dc)
                   in if i < n - 1
                        then
                          let next = chars !! (i + 1)
                              nv = vals !! (i + 1)
                           in if cv < nv
                                then
                                  if not (validSub cur next) || repeat' > 1 || (vc1 /= 0 && nv >= 5) || (lc1 /= 0 && nv >= 50) || (dc1 /= 0 && nv >= 500)
                                    then -1
                                    else let (vc2, lc2, dc2) = bump next (vc1, lc1, dc1) in go (i + 2) (result + nv - cv) 1 vc2 lc2 dc2 True cv
                                else
                                  if cur == next
                                    then if repeat' + 1 > 3 then -1 else go (i + 1) (result + cv) (repeat' + 1) vc1 lc1 dc1 sub lastSub
                                    else go (i + 1) (result + cv) 1 vc1 lc1 dc1 sub lastSub
                        else result + cv

intToRoman :: Int64 -> String
intToRoman number
  | number > 3999 || number < 1 = replicate 15 '#'
  | otherwise =
      let s = show number
          l = length s
       in concat
            [ case l - k of
                4 -> replicate (d + 1) 'M'
                3 -> wordRnHundreds !! d
                2 -> wordRnTens !! d
                _ -> wordRnUnits !! d
            | (k, ch) <- zip [0 ..] s
            , let d = ord ch - 49
            , d >= 0
            ]

cString :: String -> String
cString = takeWhile (/= '\0')

lastRelevantDecnum :: String -> Int
lastRelevantDecnum num = case lookup '.' (zip num [0 ..]) of
  Nothing -> -1
  Just p -> foldl (\r (c, k) -> if c /= '0' then k else r) p (takeWhile ((/= '\0') . fst) (zip (drop (p + 1) num) [p + 1 ..]))

-- | NUM_processor: to_char output (Left side unused) or to_number digits with the read scale.
numProcessor :: [Node] -> NumDesc -> String -> String -> Int -> Char -> Bool -> Result (String, NumDesc)
numProcessor nodes num0 inout number outPre sign isToChar = do
  let num1 = if ndZeroStart num0 /= 0 then num0 {ndZeroStart = ndZeroStart num0 - 1} else num0
  if has num1 fEEEE
    then if not isToChar then Left (sqlError "0A000" "\"EEEE\" not supported for input") else Right (number, num1)
    else do
      let fill = has num1 fFillmode
          (num2, signWrote)
            | not isToChar = (num1, False)
            | has num1 fPlus || has num1 fMinus = (num1, not (has num1 fPlus && not (has num1 fMinus)))
            | otherwise =
                let a = if sign /= '-' && fill then num1 {ndFlag = ndFlag num1 .&. complement fBracket} else num1
                    b = if ndLsign a == -1 && ndPre a == ndPreLsignNum a then a {ndLsign = 1} else a
                 in (b, sign == '+' && fill && not (has num1 fLsign))
          lastRel0 = if isToChar && fill && has num2 fDecimal then lastRelevantDecnum number else -1
          lastRel
            | lastRel0 >= 0 && ndZeroEnd num2 > outPre =
                let lastZero = min (length number - 1) (ndZeroEnd num2 - outPre)
                 in max lastRel0 lastZero
            | otherwise = lastRel0
          count0 = ndPost num2 + ndPre num2 - 1
          count = if isToChar && not signWrote && outPre == 0 then count0 + 1 else count0
          st0 =
            NP
              { npToChar = isToChar
              , npNum = num2
              , npSign = sign
              , npSignWrote = signWrote
              , npNumCount = count
              , npNumIn = False
              , npNumCurr = 0
              , npOutPre = if isToChar then outPre else 0
              , npReadDec = False
              , npReadPost = 0
              , npReadPre = 0
              , npNumber = if isToChar then number else " "
              , npNumberP = if isToChar then 0 else 1
              , npInout = inout
              , npInoutP = 0
              , npOut = []
              , npLastRel = if isToChar then lastRel else -1
              }
      -- the processor's only error (an invalid Roman numeral / ordinal) is collected after the walk
      let final = execState (walk (takeWhile ((/= NEnd) . nType) nodes)) (st0, Nothing)
      case final of
        (_, Just e) -> Left e
        (np, Nothing)
          | isToChar -> Right (cString (concat (reverse (npOut np))), npNum np)
          | otherwise ->
              let numb = npNumber np
                  numb' = if npNumberP np > 0 && at np (npNumberP np - 1) == '.' then take (npNumberP np - 1) numb else numb
               in Right (numb', (npNum np) {ndPost = npReadPost np})
  where
    walk :: [Node] -> State (NP, Maybe SqlError) ()
    walk ns = case ns of
      [] -> pure ()
      (n : more) -> do
        (np, err) <- get
        case err of
          Just _ -> pure ()
          Nothing ->
            if not isToChar && overload np
              then pure ()
              else do
                step n
                walk more
    lift :: P a -> State (NP, Maybe SqlError) a
    lift act = do
      (np, e) <- get
      let (a, np') = runP act np
      modify' (const (np', e))
      pure a
    failWith e = modify' (\(np, _) -> (np, Just e))
    step n
      | nType n /= NAction =
          if isToChar then lift (emit (nChars n)) else lift (gets npInout >>= \io -> gets npInoutP >>= \p -> advanceIn (mblenAt io p))
      | otherwise = do
          np <- gets fst
          let k = maybe "" kId (nKey n)
              num = npNum np
              fill = has num fFillmode
              consume = lift (advanceIn 1)
          case k of
            _ | k `elem` ["9", "0", "DEC", "D"] -> if isToChar then lift (numpartToChar k) else lift (numpartFromChar k) >> consume
            "COMMA"
              | isToChar -> lift (if npNumIn np then emit "," else unless fill (emit " "))
              | not (npNumIn np) && fill -> pure ()
              | inC np (npInoutP np) /= ',' -> pure ()
              | otherwise -> consume
            "G"
              | isToChar -> lift (if npNumIn np then emit "," else unless fill (emit " "))
              | not (npNumIn np) && fill -> pure ()
              | not (hasPrefixIn np ",") -> pure ()
              | otherwise -> consume
            "L" -> if isToChar then lift (emit " ") else lift (eatNonData 1)
            _ | k `elem` ["RN", "rn"] ->
                if isToChar
                  then do
                    let s0 = cString (drop (npNumberP np) (npNumber np))
                        s1 = if k == "rn" then map (\c -> if c >= 'A' && c <= 'Z' then chr (ord c + 32) else c) s0 else s0
                        s = if fill then s1 else replicate (15 - length s1) ' ' ++ s1
                    lift (emit s)
                  else do
                    r <- lift romanToInt
                    if r < 0
                      then failWith (sqlError "22P02" "invalid Roman numeral")
                      else do
                        let s = show r
                        lift (modify' (\x -> x {npNumber = npNumber x ++ s, npNumberP = npNumberP x + length s, npNum = (npNum x) {ndPre = length s, ndPost = 0}}))
            _ | k `elem` ["th", "TH"] ->
                if has num fRoman || at np 0 == '#' || npSign np == '-' || has num fDecimal
                  then pure ()
                  else
                    if isToChar
                      then case ordinalSuffix (cString (npNumber np)) (k == "TH") of
                        Right th -> lift (emit th)
                        Left e -> failWith e
                      else lift (eatNonData 2)
            _ | k `elem` ["MI", "PL"] -> do
                let want = if k == "PL" then '+' else '-'
                if isToChar
                  then lift (if npSign np == want then emit [want] else unless fill (emit " "))
                  else
                    if inC np (npInoutP np) /= want
                      then lift (eatNonData 1)
                      else lift (setSign want) >> consume
            "SG"
              | isToChar -> lift (emit [npSign np])
              | otherwise -> do
                  let c = inC np (npInoutP np)
                  if c /= '-' && c /= '+' then lift (eatNonData 1) else lift (setSign c) >> consume
            _ -> pure ()

runP :: P a -> NP -> (a, NP)
runP = runState

-- C printf conversions of a double ------------------------------------------------------------------

-- | |v|'s exact decimal expansion: coefficient digits (no leading zeros) and scale; zero is ("", 0).
exactDigits :: Double -> (String, Int)
exactDigits v
  | v == 0 = ("", 0)
  | otherwise =
      let (m, e) = decodeFloat (abs v)
       in if e >= 0
            then (show (m * 2 ^ e), 0)
            else
              let coef = m * 5 ^ negate e
                  scale = negate e
                  -- strip trailing zeros
                  (c, s) = strip coef scale
               in (show c, s)
  where
    strip c s = if s > 0 && c `mod` 10 == 0 then strip (c `div` 10) (s - 1) else (c, s)

roundDigitsHalfEven :: String -> Int -> (String, Bool)
roundDigitsHalfEven c keep
  | keep >= length c = (c ++ replicate (keep - length c) '0', False)
  | otherwise =
      let hd = take keep c
          rs = drop keep c
          up = case rs of
            (r : more)
              | r > '5' -> True
              | r == '5' -> if any (/= '0') more then True else keep > 0 && odd (ord (last hd) - 48)
            _ -> False
       in if not up then (hd, False) else carry hd
  where
    carry h =
      let (incd, cy) = foldr (\ch (acc, cyIn) -> if not cyIn then (ch : acc, False) else if ch == '9' then ('0' : acc, True) else (chr (ord ch + 1) : acc, False)) ([], True) h
       in (incd, cy)

negSign :: Double -> String
negSign v = if v < 0 || isNegativeZero v then "-" else ""

-- | "%.*f".
cFormatF :: Double -> Int -> String
cFormatF v prec
  | isNaN v = "NaN"
  | isInfinite v = negSign v ++ "Infinity"
  | otherwise =
      let p = min prec 350
          (c, s) = exactDigits v
          scaled0
            | null c = ""
            | s <= p = c ++ replicate (p - s) '0'
            | otherwise =
                let keep = length c - (s - p)
                 in if keep < 0 then "" else let (d, cy) = roundDigitsHalfEven c keep in if cy then '1' : d else d
          scaled1 = dropWhile (== '0') scaled0
          scaled = if length scaled1 < p + 1 then replicate (p + 1 - length scaled1) '0' ++ scaled1 else scaled1
          ip = take (length scaled - p) scaled
          out = ip ++ (if p > 0 then "." ++ drop (length scaled - p) scaled else "")
       in negSign v ++ out ++ replicate (prec - p) '0'

-- | "%+.*e" (forceSign) / "%.*e".
cFormatE :: Double -> Int -> Bool -> String
cFormatE v prec forceSign
  | isNaN v = "NaN"
  | isInfinite v = sgn ++ "Infinity"
  | otherwise =
      let p = min prec 350
          (c, s) = exactDigits v
          (digits, ex)
            | null c = (replicate (p + 1) '0', 0)
            | otherwise =
                let e0 = length c - 1 - s
                    (d, cy) = roundDigitsHalfEven c (p + 1)
                 in if cy then ('1' : take p d, e0 + 1) else (d, e0)
          out = take 1 digits ++ (if p > 0 then "." ++ drop 1 digits else "") ++ replicate (prec - p) '0'
       in sgn ++ out ++ "e" ++ (if ex < 0 then "-" else "+") ++ cPadInt (toInteger (abs ex)) 2
  where
    sgn = if v < 0 || isNegativeZero v then "-" else if forceSign then "+" else ""

-- | numeric_out_sci: significand rounded half away to scale digits, then e±XX (no renormalizing).
numericOutSci :: Decimal -> Int -> String
numericOutSci d scale0 =
  let scale = max 0 scale0
      neg = dCoef d < 0
      digits0 = show (abs (dCoef d))
      dscale = dScale d
   in if dCoef d == 0
        then "0" ++ (if scale > 0 then "." ++ replicate scale '0' else "") ++ "e+00"
        else
          let ex = length digits0 - 1 - dscale
              keep = scale + 1
              hd
                | keep >= length digits0 = digits0 ++ replicate (keep - length digits0) '0'
                | otherwise =
                    let h = take keep digits0
                     in if digits0 !! keep >= '5'
                          then
                            let (incd, cy) = foldr (\ch (acc, cyIn) -> if not cyIn then (ch : acc, False) else if ch == '9' then ('0' : acc, True) else (chr (ord ch + 1) : acc, False)) ([], True) h
                             in if cy then '1' : incd else incd
                          else h
              ip = length hd - scale
              sig = take ip hd ++ (if scale > 0 then "." ++ drop ip hd else "")
              out = sig ++ "e" ++ (if ex < 0 then "-" else "+") ++ cPadInt (toInteger (abs ex)) 2
           in if neg then '-' : out else out

-- to_char over numbers ------------------------------------------------------------------------------

numToCharFinish :: [Node] -> NumDesc -> String -> Int -> Char -> Result String
numToCharFinish nodes num numstr outPre sign = fromBytes . fst <$> numProcessor nodes num "" numstr outPre sign True

hashFill :: Int -> Int -> String
hashFill pre post = [if k == pre then '.' else '#' | k <- [0 .. pre + post]]

numLayout :: String -> NumDesc -> (String, Char, Int)
numLayout orgnum num =
  let (sign, numstr0) = case orgnum of
        ('-' : r) -> ('-', r)
        _ -> ('+', orgnum)
      preLen = length (takeWhile (/= '.') numstr0)
   in if preLen < ndPre num
        then (numstr0, sign, ndPre num - preLen)
        else if preLen > ndPre num then (hashFill (ndPre num) (ndPost num), sign, 0) else (numstr0, sign, 0)

prepareTemplate :: String -> Result (Maybe ([Node], NumDesc))
prepareTemplate tmpl
  | null tmpl = Right Nothing
  | otherwise = Just <$> parseFormat False prepare emptyDesc (toBytes tmpl)

-- | glibc's pow(10, n): the nearest double to 10^n except the upper neighbor at n = 23 and 210.
pow10Float :: Int -> Double
pow10Float n =
  let f = fromRational (10 ^ n) :: Double
   in if n == 23 || n == 210 then nextUp f else f
  where
    nextUp x = let (m, e) = decodeFloat x in encodeFloat (m + 1) e

-- | to_char(i16 / i32 / i64, text): int4_to_char (is8 False) or int8_to_char.
toCharInt :: Int64 -> Bool -> String -> Result String
toCharInt v0 is8 tmpl = do
  p <- prepareTemplate tmpl
  case p of
    Nothing -> Right ""
    Just (nodes, num)
      | has num fRoman ->
          let v = if v0 > 2147483647 || v0 < -2147483648 then 2147483647 else v0
           in numToCharFinish nodes num (intToRoman v) 0 '\0'
      | has num fEEEE ->
          let s
                | is8 = let x = numericOutSci (Decimal (toInteger v0) 0) (ndPost num) in if take 1 x == "-" then x else ' ' : x
                | otherwise = let x = cFormatE (fromIntegral v0) (ndPost num) True in if take 1 x == "+" then ' ' : drop 1 x else x
           in numToCharFinish nodes num s 0 '\0'
      | otherwise -> do
          (v, num1) <-
            if has num fMulti
              then do
                let m = fromIntegral (round (pow10Float (ndMulti num)) :: Integer) :: Double
                    over = sqlError "22003" (if is8 then "bigint out of range" else "integer out of range")
                    lim = if is8 then 9223372036854775808 else 2147483648 :: Integer
                    mi = round m :: Integer
                when (isNaN m || toInteger mi < negate lim || toInteger mi >= lim) $ Left over
                let r = toInteger v0 * mi
                when (r >= lim || r < negate lim) $ Left over
                Right (fromInteger r :: Int64, num {ndPre = ndPre num + ndMulti num})
              else Right (v0, num)
          let sign = if v < 0 then '-' else '+'
              orgnum = show (abs (toInteger v))
              preLen = length orgnum
              numstr0 = if ndPost num1 /= 0 then orgnum ++ "." ++ replicate (ndPost num1) '0' else orgnum
              (numstr, outPre)
                | preLen < ndPre num1 = (numstr0, ndPre num1 - preLen)
                | preLen > ndPre num1 = (hashFill (ndPre num1) (ndPost num1), 0)
                | otherwise = (numstr0, 0)
          numToCharFinish nodes num1 numstr outPre sign

-- | to_char(decimal, text): numeric_to_char.
toCharDecimal :: Decimal -> String -> Result String
toCharDecimal d tmpl = do
  p <- prepareTemplate tmpl
  case p of
    Nothing -> Right ""
    Just (nodes, num)
      | has num fRoman -> do
          r <- decRoundPlaces 0 d
          let iv = dCoef r `div` (10 ^ dScale r)
              v = if iv > 2147483647 || iv < -2147483648 then 2147483647 else fromInteger iv
          numToCharFinish nodes num (intToRoman v) 0 '\0'
      | has num fEEEE ->
          let x = numericOutSci d (ndPost num)
           in numToCharFinish nodes num (if take 1 x == "-" then x else ' ' : x) 0 '\0'
      | otherwise -> do
          let (val, num1) = if has num fMulti then (Decimal (dCoef d * 10 ^ ndMulti num) (dScale d), num {ndPre = ndPre num + ndMulti num}) else (d, num)
          x <- decRoundPlaces (toInteger (ndPost num1)) val
          let (numstr, sign, outPre) = numLayout (decRender x) num1
          numToCharFinish nodes num1 numstr outPre sign

-- | to_char(f32 / f64, text): digits beyond FLT_DIG / DBL_DIG are dropped.
toCharFloat :: Double -> Bool -> String -> Result String
toCharFloat f isF32 tmpl = do
  p <- prepareTemplate tmpl
  case p of
    Nothing -> Right ""
    Just (nodes, num)
      | has num fRoman ->
          let r = roundEven f
              iv = if not (isNaN r) && r >= -2147483648 && r < 2147483648 then truncate r else 2147483647
           in numToCharFinish nodes num (intToRoman iv) 0 '\0'
      | has num fEEEE ->
          let s
                | isNaN f || isInfinite f = [if k == 0 then ' ' else if k == ndPre num + 1 then '.' else '#' | k <- [0 .. ndPre num + ndPost num + 5]]
                | otherwise = let x = cFormatE f (ndPost num) True in if take 1 x == "+" then ' ' : drop 1 x else x
           in numToCharFinish nodes num s 0 '\0'
      | otherwise -> do
          let (val, num1)
                | has num fMulti =
                    let multi = pow10Float (ndMulti num)
                        v = if isF32 then realToFrac ((realToFrac f :: Float) * (realToFrac multi :: Float)) else f * multi
                     in (v, num {ndPre = ndPre num + ndMulti num})
                | otherwise = (f, num)
              dig = if isF32 then 6 else 15
              preLen = length (cFormatF (abs val) 0)
              num2
                | preLen >= dig = num1 {ndPost = 0}
                | preLen + ndPost num1 > dig = num1 {ndPost = dig - preLen}
                | otherwise = num1
              (numstr, sign, outPre) = numLayout (cFormatF val (ndPost num2)) num2
          numToCharFinish nodes num2 numstr outPre sign
  where
    roundEven x
      | isNaN x || isInfinite x = x
      | otherwise =
          let fl = fromIntegral (floor x :: Integer)
              diff = x - fl
           in if diff > 0.5 then fl + 1 else if diff < 0.5 then fl else if even (floor x :: Integer) then fl else fl + 1

-- to_number ----------------------------------------------------------------------------------------

-- | to_number(text, text): the digits read as numeric(pre + V + scale, scale), then × 10^-V via the
-- supplied power function (numeric_power's result scale). Nothing for an empty template.
toNumberText :: (Decimal -> IO Decimal) -> String -> String -> IO (Result (Maybe Decimal))
toNumberText powNeg input tmpl
  | null tmpl = pure (Right Nothing)
  | otherwise = case parsed of
      Left e -> pure (Left e)
      Right (d, num) ->
        if has num fMulti
          then do
            p <- powNeg (Decimal (negate (toInteger (ndMulti num))) 0)
            pure (Just <$> decMul d p)
          else pure (Right (Just d))
  where
    parsed = do
      (nodes, num) <- parseFormat False prepare emptyDesc (toBytes tmpl)
      (numstr, num') <- numProcessor nodes num (toBytes input) "" 0 '\0' False
      let scale = ndPost num'
          precision = ndPre num' + ndMulti num' + scale
      d <- parseNumericIn numstr
      r <- decRoundPlaces (toInteger scale) d
      let digits = length (show (abs (dCoef r)))
          intDigits = digits - dScale r
      when (dCoef r /= 0 && intDigits > precision - scale) $ Left (sqlError "22003" "numeric field overflow")
      Right (r, num')

parseNumericIn :: String -> Result Decimal
parseNumericIn s0 = do
  let bad = sqlError "22P02" ("invalid input syntax for type numeric: \"" ++ fromBytes s0 ++ "\"")
      sp = " \t\n\v\f\r" :: String
      s1 = dropWhile (`elem` sp) s0
      (neg, s2) = case s1 of
        (c : r) | c `elem` ("+-" :: String) -> (c == '-', r)
        _ -> (False, s1)
      intPart = takeWhile isDigitB s2
      s3 = drop (length intPart) s2
      (frac, s4) = case s3 of
        ('.' : r) -> let fr = takeWhile isDigitB r in (fr, drop (length fr) r)
        _ -> ("", s3)
      s5 = dropWhile (`elem` sp) s4
  if not (null s5) || null (intPart ++ frac)
    then Left bad
    else do
      let coef = read (intPart ++ frac) :: Integer
      decChecked (Decimal (if neg then negate coef else coef) (length frac))
