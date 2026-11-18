-- | The VARIADIC text builders (string-functions.md §6): concat, concat_ws and format, over a
-- spread of heterogeneous arguments or one VARIADIC array. Arguments render through their output
-- text (booleans t/f; a timestamptz in the session zone, one timezone unit each).
module Jed.TextBuild
  ( textBuildCall
  , outputText
  ) where

import Control.Exception (throwIO)
import Control.Monad (forM, unless, when)
import Data.Char (isDigit)
import Data.Int (Int64)
import Jed.Ast
import Jed.AstUtil
import Jed.Casts (castValue)
import Jed.Error
import Jed.Expr
import Jed.Gen.Costs
import Jed.Gen.Keywords
import Jed.Meter
import Jed.Render (renderValue)
import Jed.Resolve (resolve)
import Jed.Types
import Jed.Utf8 (utf8Length)
import Jed.Value

-- | A value's output text, charging a timezone unit per finite timestamptz it contains.
outputText :: Meter -> Value -> IO String
outputText m v = do
  chargeZones v
  pure $ case vDatum v of
    DBool b -> if b then "t" else "f"
    _ -> renderValue (mZone m) v
  where
    chargeZones x = case vDatum x of
      DTs u | tKind (vType x) == KTimestamptz && u /= minBound && u /= maxBound -> chargeN m costTimezone
      DArray a -> mapM_ chargeZones (arrElems a)
      DRow fs -> mapM_ chargeZones fs
      _ -> pure ()

-- | Resolve concat / concat_ws / format, or Nothing.
textBuildCall :: Resolver -> FuncCall -> IO (Maybe Expression)
textBuildCall r f = case fName f of
  "concat" -> build 0
  "concat_ws" -> build 1
  "format" -> build 1
  _ -> pure Nothing
  where
    name = fName f
    isVariadic e = case unwrap e of
      Unary "variadic" _ -> True
      _ -> False
    build fixed = do
      let args = fArgs f
      when (length args < (if name == "format" then 1 else fixed + 1)) $ throwIO (undefinedFunction ("function " ++ name ++ "() does not exist"))
      let variadicArr = case drop fixed args of
            [x] | isVariadic x -> True
            _ -> False
      fixedEs <- forM (take fixed args) $ \a -> resolve r a (Just tText)
      forM_' fixedEs $ \e -> unless (tKind (exType e) == KText) $ throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
      rest <- forM (drop fixed args) $ \a -> case unwrap a of
        Unary "variadic" x -> do
          e <- resolve r x Nothing
          unless (tKind (exType e) `elem` [KArray, KUnknown]) $ throwIO (typeMismatch "VARIADIC argument must be an array")
          pure e
        _ -> do
          e <- resolve r a Nothing
          if tKind (exType e) == KUnknown && not (isNullLit a) then resolve r a (Just tText) else pure e
      let allArgs = fixedEs ++ rest
          allConst = all exConstant allArgs
      pure . Just . (\e -> e {exNode = NCall name allArgs}) . mkExpr tText $ \m -> do
        operation m
        fvs <- mapM (\e -> exRun e m) fixedEs
        rvs <- mapM (\e -> exRun e m) rest
        let items
              | variadicArr = case rvs of
                  [av] | isNull av -> if name == "format" then Just [] else Nothing
                  [av] -> Just (elementsOf av)
                  _ -> Just []
              | otherwise = Just rvs
        case items of
          Nothing -> pure (nullOf tText)
          Just vs -> case name of
            "concat" -> do
              parts <- mapM (outputText m) [v | v <- vs, not (isNull v)]
              let out = concat parts
              unless allConst $ scalarInput m (fromIntegral (utf8Length out)) >> guard m
              pure (vText out)
            "concat_ws" ->
              if isNull (head fvs)
                then pure (nullOf tText)
                else do
                  let sep = textOf (head fvs)
                  parts <- mapM (outputText m) [v | v <- vs, not (isNull v)]
                  let size = sum (map utf8Length parts) + max 0 (length parts - 1) * utf8Length sep
                  admit m size
                  pure (vText (joinWith sep parts))
            _ ->
              if isNull (head fvs)
                then pure (nullOf tText)
                else do
                  let fmt = textOf (head fvs)
                  scalarInput m (fromIntegral (utf8Length fmt))
                  guard m
                  pieces <- runFormat m fmt vs
                  let size = sum [toInteger pad + toInteger (utf8Length txt) | (pad, _, txt) <- pieces]
                  when (size > 0x3fffffff) $ throwIO (sqlError "54000" "requested length too large")
                  admit m (fromInteger size)
                  pure (vText (concat [if lw then txt ++ replicate pad ' ' else replicate pad ' ' ++ txt | (pad, lw, txt) <- pieces]))
    forM_' xs g = mapM_ g xs
    admit m size = do
      when (size > 0x3fffffff) $ throwIO (sqlError "54000" "requested length too large")
      scalarInput m (fromIntegral size)
      guard m
      scalarReserve m (fromIntegral size)

joinWith :: String -> [String] -> String
joinWith _ [] = ""
joinWith sep (x : xs) = x ++ concatMap (sep ++) xs

elementsOf :: Value -> [Value]
elementsOf v = case vDatum v of
  DArray a -> arrElems a
  _ -> []

-- | PostgreSQL's text_format, as (padding, left-aligned, text) pieces so the caller can size the
-- result before building it.
runFormat :: Meter -> String -> [Value] -> IO [(Int, Bool, String)]
runFormat m fmt args = go fmt 0 []
  where
    nargs = length args
    bad msg = throwIO (sqlError "22023" msg)
    go s next acc = case s of
      [] -> pure (reverse acc)
      ('%' : '%' : rest) -> go rest next ((0, False, "%") : acc)
      ('%' : rest) -> do
        (argPos, r1) <- position rest
        (leftFlag, r2) <- pure (case r1 of ('-' : x) -> (True, x); _ -> (False, r1))
        (width, next1, r3) <- widthP r2 next
        case r3 of
          [] -> bad "unterminated format() type specifier"
          (t : r4) -> do
            unless (t `elem` ("sIL" :: String)) $ bad ("unrecognized format() type specifier \"" ++ [t] ++ "\"")
            let idx = maybe next1 (subtract 1) argPos
            when (idx >= nargs) $ bad "too few arguments for format()"
            let v = args !! idx
            txt <- case t of
              's' -> if isNull v then pure "" else outputText m v
              'I' -> do
                when (isNull v) $ throwIO (sqlError "22004" "null values cannot be formatted as an SQL identifier")
                quoteIdent <$> outputText m v
              _ -> if isNull v then pure "NULL" else quoteLiteral <$> outputText m v
            let (lw, w) = case width of
                  Nothing -> (leftFlag, 0)
                  Just n -> (leftFlag || n < 0, abs n)
                padN = max 0 (w - length txt)
            go r4 (idx + 1) ((padN, lw, txt) : acc)
      (c : rest) -> go rest next ((0, False, [c]) : acc)
    position s =
      let (ds, r) = span isDigit s
       in case r of
            ('$' : r')
              | not (null ds) -> do
                  n <- number ds
                  when (n == 0) $ bad "format specifies argument 0, but arguments are numbered from 1"
                  pure (Just (fromInteger n), r')
            _ -> pure (Nothing, s)
    widthP s next = case s of
      ('*' : r) ->
        let (ds, r1) = span isDigit r
         in if null ds
              then do
                when (next >= nargs) $ bad "too few arguments for format()"
                w <- widthArg (args !! next)
                pure (Just w, next + 1, r1)
              else case r1 of
                ('$' : r2) -> do
                  n <- number ds
                  when (n == 0) $ bad "format specifies argument 0, but arguments are numbered from 1"
                  let i = fromInteger n - 1
                  when (i >= nargs) $ bad "too few arguments for format()"
                  w <- widthArg (args !! i)
                  pure (Just w, i + 1, r2)
                _ -> bad "width argument position must be ended by \"$\""
      _ ->
        let (ds, r) = span isDigit s
         in if null ds then pure (Nothing, next, s) else (\n -> (Just (fromInteger n), next, r)) <$> number ds
    number ds = do
      let n = read ds :: Integer
      when (n > 2147483647) $ throwIO (sqlError "22003" "number is out of range")
      pure n
    widthArg v
      | isNull v = pure 0
      | isInteger (vType v) = do
          let n = toInteger (intOf v)
          when (n > 2147483647 || n <= -2147483648) $ throwIO (sqlError "22003" "number is out of range")
          pure (fromInteger n)
      | otherwise = do
          t <- outputText m v
          w <- castValue (Just m) (vText t) tI32
          let n = toInteger (intOf w)
          when (n == -2147483648) $ throwIO (sqlError "22003" "number is out of range")
          pure (fromInteger n)

quoteLiteral :: String -> String
quoteLiteral s =
  let body = concatMap (\c -> if c == '\'' then "''" else if c == '\\' then "\\\\" else [c]) s
   in (if '\\' `elem` s then "E" else "") ++ "'" ++ body ++ "'"

quoteIdent :: String -> String
quoteIdent s
  | safe && s `notElem` quotedKeywords = s
  | otherwise = "\"" ++ concatMap (\c -> if c == '"' then "\"\"" else [c]) s ++ "\""
  where
    safe = case s of
      (c : cs) -> (c `elem` ['a' .. 'z'] || c == '_') && all (\x -> x `elem` ['a' .. 'z'] || isDigit x || x == '_') cs
      [] -> False

_unusedTB :: Int64
_unusedTB = 0
