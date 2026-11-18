-- | The SQL/JSON path evaluator (spec/design/jsonpath.md §3–§7): a depth-first walk producing an
-- ordered sequence of jsonb items, lax unwrapping and navigation-error suppression vs strict, the
-- three-valued predicates, arithmetic and item methods, PostgreSQL's `.keyvalue()` ids, and the
-- jsonpath_step / jsonpath_compile cost units; plus the jsonb_path_* functions, `@?` / `@@`, and the
-- jsonb_path_query generator.
module Jed.JsonPathEval
  ( PathRun (..)
  , runPath
  , pathCall
  , pathBinary
  , pathSrf
  , chargeCompile
  , Item (..)
  ) where

import Control.Exception (catch, throwIO)
import Jed.JsonCore (checkJsonDepth)
import Control.Monad (foldM, forM, forM_, unless, when)
import Data.Char (isDigit, isSpace, toLower)
import Data.IORef
import Data.Int (Int64)
import Data.List (isPrefixOf)
import Data.Maybe (fromMaybe, isJust)
import Data.Ratio (denominator, numerator)
import qualified Data.IntSet as IS
import Data.Array (listArray)
import Jed.Ast hiding (Item)
import Jed.AstUtil
import Jed.Casts (castValue, throwR)
import Jed.Compare (decimalWork)
import Jed.Decimal
import Jed.Error
import Jed.Expr
import Jed.Gen.Costs
import Jed.JsonPath (regexModeFor)
import Jed.JsonTypes
import Jed.Meter
import Jed.Payload (payload)
import Jed.Regex (Program (..), compileRegex, foldAscii, foldPattern, searchFrom)
import Jed.Resolve (resolve)
import Jed.Types
import Jed.Utf8 (utf8Length)
import Jed.Value

-- Items ---------------------------------------------------------------------------------------------

-- | A sequence item: its value and its place in a base object's binary layout (for `.keyvalue()`).
data Item = Item {iJ :: Json, iBase :: Int, iPos :: Int}

plain :: Json -> Item
plain j = Item j 0 0

align4 :: Int -> Int
align4 n = (n + 3) `div` 4 * 4

isContainer :: Json -> Bool
isContainer j = case j of
  JArray _ -> True
  JObject _ -> True
  _ -> False

-- | PostgreSQL's numeric datum size: varlena header, short or long header, base-10000 groups.
numericSize :: Decimal -> Int
numericSize d =
  let c = abs (dCoef d)
      s = max 0 (dScale d)
      digits = show c
      padded = replicate (max 0 (s + 1 - length digits)) '0' ++ digits
      (ip, fp) = splitAt (length padded - s) padded
      ip' = replicate ((4 - length ip `mod` 4) `mod` 4) '0' ++ ip
      fp' = fp ++ replicate ((4 - length fp `mod` 4) `mod` 4) '0'
      groups = chunks (ip' ++ fp')
      w0 = length ip' `div` 4 - 1
      lead = length (takeWhile (== "0000") groups)
      kept = reverse (dropWhile (== "0000") (reverse (drop lead groups)))
      weight = if null kept then 0 else w0 - lead
      short = dScale d <= 63 && weight >= -64 && weight <= 63
   in 4 + (if short then 2 else 4) + 2 * length kept
  where
    chunks xs = case xs of
      [] -> []
      _ -> take 4 xs : chunks (drop 4 xs)

-- | The end of a value laid out from buffer position @pos@.
layEnd :: Json -> Int -> Int
layEnd j pos = case j of
  JNull -> pos
  JBool _ -> pos
  JString s -> pos + utf8Length s
  JNumber d -> align4 pos + numericSize d
  JArray es -> foldl (flip layEnd) (align4 pos + 4 + 4 * length es) es
  JObject kvs -> foldl (\p (_, v) -> layEnd v p) (align4 pos + 4 + 8 * length kvs + sum [utf8Length k | (k, _) <- kvs]) kvs

startOf :: Json -> Int -> Int
startOf j pos = case j of
  JNumber _ -> align4 pos
  _ | isContainer j -> align4 pos
  _ -> pos

-- | The children of a container item, each with its layout position.
childrenOf :: Item -> [(Maybe String, Item)]
childrenOf it = case iJ it of
  JArray es -> go (align4 (iPos it) + 4 + 4 * length es) [(Nothing, e) | e <- es]
  JObject kvs -> go (align4 (iPos it) + 4 + 8 * length kvs + sum [utf8Length k | (k, _) <- kvs]) [(Just k, v) | (k, v) <- kvs]
  _ -> []
  where
    go _ [] = []
    go p ((k, v) : rest) = (k, Item v (iBase it) (startOf v p)) : go (layEnd v p) rest

-- Evaluation ----------------------------------------------------------------------------------------

-- | A SQL/JSON error: navigation (suppressible in lax / below `.**`) or not.
data JErr = JErr {jeNav :: Bool, jeErr :: SqlError}

type R = IO (Either JErr Bool)

type Sink = Item -> R

data Env = Env
  { eMeter :: Meter
  , eStrict :: Bool
  , eRoot :: Item
  , eCurrent :: Item
  , eVar :: String -> IO (Maybe Item)
  , eKv :: IORef Int
  , eSuppress :: Bool -- ^ below `.**`: navigation errors suppressed in either mode
  , eLast :: Maybe Int
  , eExists :: Bool -- ^ an existence test (unary operators skip non-numbers in lax)
  }

step :: Env -> Int -> IO ()
step env n = when (n > 0) $ do
  chargeN (eMeter env) (fromIntegral n * costJsonpathStep)
  guard (eMeter env)

lax :: Env -> Bool
lax = not . eStrict

-- | A navigation failure: no item in lax or below `.**`, else the error.
nav :: Env -> String -> String -> R
nav env code msg = if lax env || eSuppress env then pure (Right True) else pure (Left (JErr True (sqlError code msg)))

jerr :: String -> String -> Either JErr a
jerr code msg = Left (JErr False (sqlError code msg))

-- | Run a sequence of actions over items, stopping at an error or a stop.
each :: [a] -> (a -> R) -> R
each xs f = case xs of
  [] -> pure (Right True)
  (x : rest) -> do
    r <- f x
    case r of
      Right True -> each rest f
      _ -> pure r

emit :: Env -> Sink -> Item -> R
emit env sink it = step env 1 >> sink it

evalExpr :: Env -> JPExpr -> Sink -> R
evalExpr env e sink = case e of
  JPRoot -> sink (eRoot env)
  JPCurrent -> sink (eCurrent env)
  JPLast -> case eLast env of
    Just n -> sink (plain (JNumber (decFromInteger (toInteger n))))
    Nothing -> pure (jerr "42601" "LAST is allowed only in array subscripts")
  JPVar v -> do
    mi <- eVar env v
    case mi of
      Just it -> sink it
      Nothing -> throwIO (sqlError "42704" ("could not find jsonpath variable \"" ++ v ++ "\""))
  JPLit j -> sink (plain j)
  JPParen x -> evalExpr env x sink
  JPPredVal p -> do
    t <- evalPred env p
    sink (plain (truthJson t))
  -- an accessor after the base means the base's items are needed (no existence skip, §3.2)
  JPPath b accs -> evalExpr (if null accs then env else env {eExists = False}) b (applyAccs env accs sink)
  JPBin o a b -> do
    la <- collect env a True
    case la of
      Left er -> pure (Left er)
      Right ls -> do
        lb <- collect env b True
        case lb of
          Left er -> pure (Left er)
          Right rs -> case (ls, rs) of
            ([Item (JNumber x) _ _], [Item (JNumber y) _ _]) -> do
              step env 1
              unless (o == "/" || o == "%") (decimalWork (eMeter env) o x y)
              when ((o == "/" || o == "%") && dCoef y /= 0) (decimalWork (eMeter env) o x y)
              let res = case o of
                    "+" -> decChecked (decAddUncapped x y)
                    "-" -> decChecked (decAddUncapped x (decNegate y))
                    "*" -> decMul x y
                    "/" -> decDiv x y
                    _ -> decMod x y
              case res of
                Left er -> pure (Left (JErr False er))
                Right d -> emit env sink (plain (JNumber d))
            ([Item (JNumber _) _ _], _) -> pure (jerr "22038" ("right operand of jsonpath operator " ++ o ++ " is not a single numeric value"))
            _ -> pure (jerr "22038" ("left operand of jsonpath operator " ++ o ++ " is not a single numeric value"))
  JPUn o a ->
    evalExpr env a $ \it -> do
      let items = if lax env then unwrapOne (iJ it) it else [it]
      each items $ \x -> do
        step env 1
        case iJ x of
          JNumber d -> emit env sink (plain (JNumber (if o == "-" then decNegate d else d)))
          _ | lax env && eExists env -> pure (Right True)
            | otherwise -> pure (jerr "2203B" ("operand of unary jsonpath operator " ++ o ++ " is not a numeric value"))

-- | An array item unwrapped one level (lax), else the item itself.
unwrapOne :: Json -> Item -> [Item]
unwrapOne j it = case j of
  JArray _ -> map snd (childrenOf it)
  _ -> [it]

-- | A whole operand sequence (arithmetic operands, lax-unwrapped one level when asked).
collect :: Env -> JPExpr -> Bool -> IO (Either JErr [Item])
collect env e unwrap = do
  ref <- newIORef []
  r <- evalExpr env {eExists = False} e $ \it -> do
    modifyIORef' ref (\xs -> reverse (if unwrap && lax env then unwrapOne (iJ it) it else [it]) ++ xs)
    pure (Right True)
  case r of
    Left er -> pure (Left er)
    Right _ -> Right . reverse <$> readIORef ref

applyAccs :: Env -> [JPAcc] -> Sink -> Sink
applyAccs env accs sink = case accs of
  [] -> sink
  (AAny lo hi : rest) -> \it -> anyLevel env lo hi it (applyAccs env {eSuppress = True} rest sink)
  (a : rest) -> \it -> applyAcc env a it (applyAccs env rest sink)

-- | `.**{lo to hi}` (§3.3): the item (level 0) and a depth-first preorder walk of its
-- descendants; each emitted item continues with navigation errors suppressed.
anyLevel :: Env -> Int -> Int -> Item -> Sink -> R
anyLevel env lo hi it sub = do
  step env 1
  let lo' = if lo < 0 then maxBound else lo
      hi' = if hi < 0 then maxBound else hi
      leavesOnly = lo < 0 && hi < 0
      walk x level = each (map snd (childrenOf x)) $ \c -> do
        step env 1
        r <-
          if (level >= lo' && level <= hi') || (leavesOnly && not (isContainer (iJ c)))
            then step env 1 >> sub c
            else pure (Right True)
        case r of
          Right True | level < hi' && isContainer (iJ c) -> walk c (level + 1)
          _ -> pure r
  r0 <- if lo' == 0 then step env 1 >> sub it else pure (Right True)
  case r0 of
    Right True | hi' > 0 && isContainer (iJ it) -> walk it (1 :: Int)
    _ -> pure r0

-- | Lax applies an accessor, filter, or method (bar type/size) to each element of an array.
laxEach :: Env -> Item -> (Item -> R) -> R
laxEach env it f = case iJ it of
  JArray _ | lax env -> each (map snd (childrenOf it)) (\x -> step env 1 >> f x)
  _ -> step env 1 >> f it

applyAcc :: Env -> JPAcc -> Item -> Sink -> R
applyAcc env acc it sink = case acc of
  AMember k -> laxEach env it $ \x -> case iJ x of
    JObject kvs -> do
      let examined = length (takeWhile ((/= k) . fst) kvs)
          found = examined < length kvs
      step env (if found then examined + 1 else examined)
      if found
        then emit env sink (snd (childrenOf x !! examined))
        else nav env "2203A" ("JSON object does not contain key \"" ++ k ++ "\"")
    _ -> nav env "2203A" "jsonpath member accessor can only be applied to an object"
  AWildMember -> laxEach env it $ \x -> case iJ x of
    JObject _ -> each (map snd (childrenOf x)) (emit env sink)
    _ -> nav env "2203C" "jsonpath wildcard member accessor can only be applied to an object"
  AWildElem -> do
    step env 1
    case iJ it of
      JArray _ -> each (map snd (childrenOf it)) (emit env sink)
      _ | lax env -> emit env sink it
        | eSuppress env -> pure (Right True)
        | otherwise -> pure (Left (JErr True (sqlError "22039" "jsonpath wildcard array accessor can only be applied to an array")))
  ASubs subs -> do
    step env 1
    let arr = case iJ it of
          JArray _ -> Just (map snd (childrenOf it))
          _ | lax env -> Just [it]
          _ -> Nothing
    case arr of
      Nothing
        | eSuppress env -> pure (Right True)
        | otherwise -> pure (Left (JErr True (sqlError "22039" "jsonpath array accessor can only be applied to an array")))
      Just els -> do
        let size = length els
            env' = env {eLast = Just (size - 1)}
        each subs $ \(fe, te) -> do
          fr <- subscript env' fe
          case fr of
            Left er -> pure (Left er)
            Right from -> do
              tr <- maybe (pure (Right from)) (subscript env') te
              case tr of
                Left er -> pure (Left er)
                Right to -> do
                  let bad = from < 0 || from > to || to >= size
                  if bad && not (lax env) && not (eSuppress env)
                    then pure (Left (JErr True (sqlError "22033" "jsonpath array subscript is out of bounds")))
                    else do
                      let lo = max 0 from
                          hi = min (size - 1) to
                      each [els !! i | i <- [lo .. hi]] (emit env sink)
  AAny lo hi -> anyLevel env lo hi it sink
  AFilter p -> laxEach env it $ \x -> do
    t <- evalPred env {eCurrent = x} p
    if t == TTrue then emit env sink x else pure (Right True)
  AMethod nm args
    | nm `elem` ["type", "size"] -> step env 1 >> method env nm args it sink
    | otherwise -> laxEach env it $ \x -> method env nm args x sink

-- | A subscript: one number, truncated toward zero, within the integer range.
subscript :: Env -> JPExpr -> IO (Either JErr Int)
subscript env e = do
  r <- collect env e False
  pure $ case r of
    Left er -> Left er
    Right [Item (JNumber d) _ _] ->
      let n = truncate (toRational' d) :: Integer
       in if n < -2147483648 || n > 2147483647 then jerr "22033" "jsonpath array subscript is out of integer range" else Right (fromInteger n)
    Right _ -> jerr "22033" "jsonpath array subscript is not a single numeric value"

toRational' :: Decimal -> Rational
toRational' d = fromInteger (dCoef d) / (10 ^^ dScale d)

-- Predicates -----------------------------------------------------------------------------------------

data Truth = TTrue | TFalse | TUnk
  deriving (Eq)

truthJson :: Truth -> Json
truthJson t = case t of
  TTrue -> JBool True
  TFalse -> JBool False
  TUnk -> JNull

kleeneAnd, kleeneOr :: Truth -> Truth -> Truth
kleeneAnd a b
  | a == TFalse || b == TFalse = TFalse
  | a == TUnk || b == TUnk = TUnk
  | otherwise = TTrue
kleeneOr a b
  | a == TTrue || b == TTrue = TTrue
  | a == TUnk || b == TUnk = TUnk
  | otherwise = TFalse

-- | An operand sequence evaluated silently: Nothing when it raised a SQL/JSON error.
operandSeq :: Env -> JPExpr -> IO (Maybe [Item])
operandSeq env e = do
  r <- collect env e (not (isLiteral e))
  pure (either (const Nothing) Just r)
  where
    isLiteral x = case x of
      JPLit _ -> True
      _ -> False

evalPred :: Env -> JPPred -> IO Truth
evalPred env p = case p of
  PAnd a b -> do
    x <- evalPred env a
    y <- evalPred env b
    pure (kleeneAnd x y)
  POr a b -> do
    x <- evalPred env a
    y <- evalPred env b
    pure (kleeneOr x y)
  PNot a -> do
    x <- evalPred env a
    pure (case x of TTrue -> TFalse; TFalse -> TTrue; TUnk -> TUnk)
  PUnknown a -> do
    x <- evalPred env a
    pure (if x == TUnk then TTrue else TFalse)
  PExists e -> do
    found <- newIORef False
    r <- evalExpr env {eExists = True} e (\_ -> writeIORef found True >> pure (Right (eStrict env)))
    f <- readIORef found
    pure $ case r of
      Left _ -> TUnk
      _ -> if f then TTrue else TFalse
  PCmp o a b -> do
    ma <- operandSeq env a
    case ma of
      Nothing -> pure TUnk
      Just ls -> do
        mb <- operandSeq env b
        case mb of
          Nothing -> pure TUnk
          Just rs -> existential env [(x, y) | x <- ls, y <- rs] (\(x, y) -> comparePair env o (iJ x) (iJ y))
  PStarts a r -> do
    ma <- operandSeq env a
    case ma of
      Nothing -> pure TUnk
      Just ls -> do
        rv <- case r of
          Left s -> pure (JString s)
          Right v -> do
            mi <- eVar env v
            maybe (throwIO (sqlError "42704" ("could not find jsonpath variable \"" ++ v ++ "\""))) (pure . iJ) mi
        existential env ls $ \x -> do
          step env 1
          case (iJ x, rv) of
            (JString s, JString pre) -> do
              let w = min (length s) (length pre)
              when (w > 1) $ chargeN (eMeter env) (fromIntegral (w - 1) * costVarlenCompare)
              pure (if pre `isPrefixOf` s then TTrue else TFalse)
            _ -> pure TUnk
  PLike a pat flags -> do
    let ci = 'i' `elem` flags
    -- with q the pattern is literal, so i folds every character (escapes included)
    prog <- throwR (likeProgram pat flags)
    ma <- operandSeq env a
    case ma of
      Nothing -> pure TUnk
      Just ls -> existential env ls $ \x -> do
        step env 1
        case iJ x of
          JString s -> do
            let s' = if ci then map foldAscii s else s
                arr = listArray (0, length s' - 1) s'
            hit <- searchFrom (eMeter env) prog arr (length s') 0 IS.empty
            pure (if isJust hit then TTrue else TFalse)
          _ -> pure TUnk

-- | Combine pair results: lax stops at the first true, strict at the first unknown (§4.4 rule 3).
existential :: Env -> [a] -> (a -> IO Truth) -> IO Truth
existential env xs f = go xs False
  where
    go [] unknown = pure (if unknown then TUnk else TFalse)
    go (x : rest) unknown = do
      t <- f x
      case t of
        TTrue | lax env -> pure TTrue
        TTrue -> do
          more <- go rest unknown
          pure (if more == TUnk then TUnk else TTrue)
        TUnk | eStrict env -> pure TUnk
        TUnk -> go rest True
        TFalse -> go rest unknown

comparePair :: Env -> String -> Json -> Json -> IO Truth
comparePair env o a b = do
  step env 1
  let decide c = case o of
        "==" -> c == EQ
        "!=" -> c /= EQ
        "<" -> c == LT
        "<=" -> c /= GT
        ">" -> c == GT
        _ -> c /= LT
      t c = if decide c then TTrue else TFalse
  case (a, b) of
    (JNull, JNull) -> pure (t EQ)
    (JNull, _) -> pure (if o == "!=" then TTrue else TFalse)
    (_, JNull) -> pure (if o == "!=" then TTrue else TFalse)
    (JNumber x, JNumber y) -> do
      decimalWork (eMeter env) "=" x y
      pure (t (compare x y))
    (JString x, JString y) -> do
      let w = min (length x) (length y)
      when (w > 1) $ chargeN (eMeter env) (fromIntegral (w - 1) * costVarlenCompare)
      pure (t (compare x y))
    (JBool x, JBool y) -> pure (t (compare x y))
    _ -> pure TUnk

-- Item methods -------------------------------------------------------------------------------------

method :: Env -> String -> [Json] -> Item -> Sink -> R
method env nm args it sink = case (nm, iJ it) of
  ("type", j) -> out (JString (typeName' j))
  ("size", JArray es) -> out (JNumber (decFromInteger (toInteger (length es))))
  ("size", _)
    | lax env -> out (JNumber (decFromInteger 1))
    | eSuppress env -> pure (Right True)
    | otherwise -> pure (Left (JErr True (sqlError "22039" "jsonpath item method .size() can only be applied to an array")))
  (m, JNumber d) | m `elem` ["abs", "floor", "ceiling"] ->
    case (case m of "abs" -> Right (decAbs d); "floor" -> decFloor d; _ -> decCeil d) of
      Left e -> throwIO e
      Right r -> out (JNumber r)
  (m, _) | m `elem` ["abs", "floor", "ceiling"] -> bad22036 ("jsonpath item method ." ++ m ++ "() can only be applied to a numeric value")
  ("double", JNumber d) -> do
    let x = fromRational (toRational' d) :: Double
    if isInfinite x || (x == 0 && dCoef d /= 0)
      then bad22036 ("argument \"" ++ decRender d ++ "\" of jsonpath item method .double() is invalid for type double precision")
      else out (JNumber d)
  ("double", JString s) -> case readFloat8 s of
    Nothing -> bad22036 ("argument \"" ++ s ++ "\" of jsonpath item method .double() is invalid for type double precision")
    Just x
      | isNaN x || isInfinite x -> bad22036 "NaN or Infinity is not allowed for jsonpath item method .double()"
      | otherwise -> out (JNumber (float8Numeric x))
  ("double", _) -> bad22036 "jsonpath item method .double() can only be applied to a string or numeric value"
  (m, JNumber d) | m `elem` ["bigint", "integer"] -> case decToIntegerRounded d of
    Right n | inRange m n -> out (JNumber (decFromInteger n))
    _ -> bad22036 ("argument \"" ++ decRender d ++ "\" of jsonpath item method ." ++ m ++ "() is invalid for type " ++ m)
  (m, JString s) | m `elem` ["bigint", "integer"] -> do
    r <- tryCast (vText s) (if m == "bigint" then tI64 else tI32)
    case r of
      Just v -> out (JNumber (decFromInteger (toInteger (intOf v))))
      Nothing -> bad22036 ("argument \"" ++ s ++ "\" of jsonpath item method ." ++ m ++ "() is invalid for type " ++ m)
  (m, _) | m `elem` ["bigint", "integer"] -> bad22036 ("jsonpath item method ." ++ m ++ "() can only be applied to a string or numeric value")
  ("boolean", JBool b) -> out (JBool b)
  ("boolean", JNumber d) -> do
    r <- tryCast (vText (decRender d)) tI32
    case r of
      Just v -> out (JBool (intOf v /= 0))
      Nothing -> bad22036 ("argument \"" ++ decRender d ++ "\" of jsonpath item method .boolean() is invalid for type boolean")
  ("boolean", JString s) -> case parseBool s of
    Just b -> out (JBool b)
    Nothing -> bad22036 ("argument \"" ++ s ++ "\" of jsonpath item method .boolean() is invalid for type boolean")
  ("boolean", _) -> bad22036 "jsonpath item method .boolean() can only be applied to a boolean, string, or numeric value"
  (m, JNumber d) | m `elem` ["number", "decimal"] -> decimalArgs d
  (m, JString s) | m `elem` ["number", "decimal"] -> do
    let low = map toLower (trim s)
    if low `elem` ["nan", "infinity", "-infinity", "+infinity", "inf", "-inf", "+inf"]
      then bad22036 ("NaN or Infinity is not allowed for jsonpath item method ." ++ m ++ "()")
      else do
        r <- tryCast (vText s) tDecimal
        case r of
          Just v -> decimalArgs (decOf v)
          Nothing -> bad22036 ("argument \"" ++ s ++ "\" of jsonpath item method ." ++ m ++ "() is invalid for type numeric")
  (m, _) | m `elem` ["number", "decimal"] -> bad22036 ("jsonpath item method ." ++ m ++ "() can only be applied to a string or numeric value")
  ("string", JString s) -> out (JString s)
  ("string", JNumber d) -> out (JString (decRender d))
  ("string", JBool b) -> out (JString (if b then "true" else "false"))
  ("string", _) -> bad22036 "jsonpath item method .string() can only be applied to a boolean, string, numeric, or datetime value"
  ("keyvalue", JObject _) -> do
    let kids = childrenOf it
        objId = 10000000000 * toInteger (iBase it) + toInteger (align4 (iPos it))
    each kids $ \(mk, v) -> do
      n <- readIORef (eKv env)
      writeIORef (eKv env) (n + 1)
      let obj = JObject [("id", JNumber (decFromInteger objId)), ("key", JString (fromMaybe "" mk)), ("value", iJ v)]
      emit env sink (Item obj n 0)
  ("keyvalue", _) -> pure (jerr "2203C" "jsonpath item method .keyvalue() can only be applied to an object")
  _ -> throwIO (sqlError "0A000" ("jsonpath item method ." ++ nm ++ "() is not supported"))
  where
    out j = emit env sink (plain j)
    bad22036 m = pure (jerr "22036" m)
    inRange m n = if m == "bigint" then n >= -9223372036854775808 && n <= 9223372036854775807 else n >= -2147483648 && n <= 2147483647
    tryCast v t = (Just <$> castValue Nothing v t) `catchSql` (\_ -> pure Nothing)
    trim = reverse . dropWhile isSpace . reverse . dropWhile isSpace
    decimalArgs d
      | nm /= "decimal" || null args = out (JNumber d)
      | otherwise = do
          let ints = [dCoef x `div` (10 ^ max 0 (dScale x)) | JNumber x <- args]
              p = head ints
              s = if length ints > 1 then ints !! 1 else 0
          if p < -2147483648 || p > 2147483647 || s < -2147483648 || s > 2147483647
            then bad22036 "precision of jsonpath item method .decimal() is out of range for type integer"
            else
              if p < 1 || p > 1000
                then pure (Left (JErr False (sqlError "22023" ("NUMERIC precision " ++ show p ++ " must be between 1 and 1000"))))
                else
                  if s < -1000 || s > 1000
                    then pure (Left (JErr False (sqlError "22023" ("NUMERIC scale " ++ show s ++ " must be between -1000 and 1000"))))
                    else case decRoundPlaces s d of
                      Left _ -> bad22036 ("argument \"" ++ decRender d ++ "\" of jsonpath item method .decimal() is invalid for type numeric")
                      Right r ->
                        let intDigits = toInteger (decPrecision r - dScale r)
                         in if intDigits > p - s && not (dCoef r == 0)
                              then bad22036 ("argument \"" ++ decRender d ++ "\" of jsonpath item method .decimal() is invalid for type numeric")
                              else out (JNumber r)

catchSql :: IO a -> (SqlError -> IO a) -> IO a
catchSql = catch

typeName' :: Json -> String
typeName' j = case j of
  JNull -> "null"
  JBool _ -> "boolean"
  JNumber _ -> "number"
  JString _ -> "string"
  JArray _ -> "array"
  JObject _ -> "object"

-- | PostgreSQL's parse_bool.
parseBool :: String -> Maybe Bool
parseBool s0 =
  let s = map toLower s0
   in if not (null s) && (s `isPrefixOf` "true" || s `isPrefixOf` "yes") || s == "on" || s == "1"
        then Just True
        else if not (null s) && (s `isPrefixOf` "false" || s `isPrefixOf` "no") || (length s >= 2 && s `isPrefixOf` "off") || s == "0" then Just False else Nothing

-- | float8in over a string (surrounding whitespace, sign, digits, point, exponent).
readFloat8 :: String -> Maybe Double
readFloat8 s0 =
  let s = reverse (dropWhile isSpace (reverse (dropWhile isSpace s0)))
      low = map toLower s
      (sign, body) = case s of
        ('-' : r) -> (-1, r)
        ('+' : r) -> (1, r)
        _ -> (1, s)
      lowBody = map toLower body
   in if lowBody `elem` ["nan"] then Just (0 / 0)
      else if lowBody `elem` ["infinity", "inf"] then Just (sign / 0)
      else
        let (ip, r1) = span isDigit body
            (fp, r2) = case r1 of
              ('.' : r) -> span isDigit r
              _ -> ("", r1)
            hasPoint = take 1 r1 == "."
            (ex, r3) = case r2 of
              (e : r) | e `elem` ("eE" :: String) ->
                let (sg, r') = case r of
                      ('-' : x) -> (-1, x)
                      ('+' : x) -> (1, x)
                      _ -> (1, r)
                    (ds, r'') = span isDigit r'
                 in if null ds then (Nothing, r2) else (Just (sg * read ds :: Integer), r'')
              _ -> (Just 0, r2)
         in if null (ip ++ fp) || not (null r3) || ex == Nothing || (hasPoint && False) || null low
              then Nothing
              else
                let mant = read (if null (ip ++ fp) then "0" else ip ++ fp) :: Integer
                    e = fromMaybe 0 ex - toInteger (length fp)
                    q = if e >= 0 then fromInteger (mant * 10 ^ e) else fromInteger mant / fromInteger (10 ^ negate e) :: Rational
                    d = fromRational q :: Double
                 in if isInfinite d || (d == 0 && mant /= 0) then Nothing else Just (sign * d)

-- | float8_numeric: `%.15g`, the double's exact expansion rounded to 15 significant digits (ties
-- to even), trailing fractional zeros dropped.
float8Numeric :: Double -> Decimal
float8Numeric x
  | x == 0 = Decimal 0 0
  | otherwise =
      let q = toRational (abs x)
          e10 = floor (logBase 10 (fromRational q :: Double)) :: Integer
          adjust e
            | q >= 10 ^^ (e + 1) = adjust (e + 1)
            | q < 10 ^^ e = adjust (e - 1)
            | otherwise = e
          e = adjust e10
          scaleBy = 14 - e
          scaled = q * (10 ^^ scaleBy)
          n = roundHalfEven scaled
          (n', e') = if n >= 10 ^ (15 :: Integer) then (n `div` 10, e + 1) else (n, e)
          coef0 = if x < 0 then negate n' else n'
          scale0 = 14 - e'
          (c1, s1) = strip coef0 scale0
       in if s1 >= 0 then Decimal c1 (fromInteger s1) else Decimal (c1 * 10 ^ negate s1) 0
  where
    roundHalfEven r =
      let fl = floor r :: Integer
          frac = r - fromInteger fl
       in if frac > 1 / 2 then fl + 1 else if frac < 1 / 2 then fl else if even fl then fl else fl + 1
    strip c s = if s > 0 && c `mod` 10 == 0 then strip (c `div` 10) (s - 1) else (c, s)

-- Running a path -------------------------------------------------------------------------------------

data PathRun = PathRun
  { prSilent :: Bool
  , prExists :: Bool -- ^ an existence test: lax stops at the first item
  , prKvStart :: Int
  , prVars :: String -> Maybe Item
  }

-- | Charge an evaluation's compile: jsonpath_compile per canonical byte, then the like_regex
-- programs (§7).
chargeCompile :: Meter -> JsonPath -> IO ()
chargeCompile m jp = do
  chargeN m (fromIntegral (utf8Length (jpCanonical jp)) * costJsonpathCompile)
  guard m
  -- compiling the path compiles each like_regex pattern once (jsonpath.md §4.3)
  forM_ (likesOf jp) $ \(pat, flags) -> do
    prog <- throwR (likeProgram pat flags)
    chargeN m (fromIntegral (pSize prog) * costRegexCompile)
    guard m

-- | A like_regex pattern's program (the `i` fold applied; with `q` every character folds).
likeProgram :: String -> String -> Result Program
likeProgram pat flags =
  let ci = 'i' `elem` flags
      folded = if 'q' `elem` flags then map foldAscii pat else foldPattern pat
   in compileRegex (regexModeFor flags) (if ci then folded else pat)

-- | Every like_regex (pattern, flags) of a path, in source order.
likesOf :: JsonPath -> [(String, String)]
likesOf jp = case jpBody jp of
  BodyExpr e -> ex e
  BodyPred p -> pr p
  where
    ex e = case e of
      JPParen x -> ex x
      JPBin _ a b -> ex a ++ ex b
      JPUn _ a -> ex a
      JPPredVal p -> pr p
      JPPath b accs -> ex b ++ concatMap acc accs
      _ -> []
    acc a = case a of
      ASubs ss -> concat [ex x ++ maybe [] ex y | (x, y) <- ss]
      AFilter p -> pr p
      _ -> []
    pr p = case p of
      POr a b -> pr a ++ pr b
      PAnd a b -> pr a ++ pr b
      PNot a -> pr a
      PCmp _ a b -> ex a ++ ex b
      PExists e -> ex e
      PUnknown a -> pr a
      PStarts e _ -> ex e
      PLike e pat flags -> ex e ++ [(pat, flags)]

-- | Evaluate a path over a context item: the items, or the SQL/JSON error (Left) that ended it.
runPath :: Meter -> JsonPath -> Json -> PathRun -> IO (Either SqlError [Json], [Json])
runPath m jp ctx pr = do
  kv <- newIORef (prKvStart pr)
  out <- newIORef []
  let root = Item ctx 0 0
      env = Env m (jpStrict jp) root root (pure . prVars pr) kv False Nothing (prExists pr)
  r <- case jpBody jp of
    BodyExpr e -> evalExpr env e $ \it -> do
      modifyIORef' out (iJ it :)
      pure (Right (not (prExists pr && not (jpStrict jp))))
    BodyPred p -> do
      t <- evalPred env p
      modifyIORef' out (truthJson t :)
      pure (Right True)
  items <- reverse <$> readIORef out
  pure $ case r of
    Left er -> (Left (jeErr er), items)
    Right _ -> (Right items, items)

-- SQL surface -------------------------------------------------------------------------------------------

pathFunctions :: [String]
pathFunctions = [b ++ t | b <- ["jsonb_path_exists", "jsonb_path_match", "jsonb_path_query_array", "jsonb_path_query_first", "jsonb_path_query"], t <- ["", "_tz"]]

-- | Place the (target, path, vars, silent) arguments, positionally or by name (§5).
placeArgs :: Resolver -> FuncCall -> IO [Expression]
placeArgs r f = do
  let names = ["target", "path", "vars", "silent"]
      positional = [a | a <- fArgs f, not (isNamed a)]
      named = [(n, v) | NamedArg n v <- map unwrap (fArgs f)]
      isNamed a = case unwrap a of
        NamedArg _ _ -> True
        _ -> False
      slot i = if i < length positional then Just (positional !! i) else lookup (names !! i) named
  when (length positional + length named > 4) $ throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))
  forM_ named $ \(n, _) -> unless (n `elem` names) $ throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))
  when (length positional > 4 || length positional < 2 && (isJust (lookup "target" named) == False || isJust (lookup "path" named) == False) && length positional < 2) $
    when (length positional + length named < 2) $ throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))
  target <- maybe (throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))) (\a -> resolve r a (Just tJsonb)) (slot 0)
  path <- maybe (throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))) (\a -> resolve r a (Just tJsonpath)) (slot 1)
  vars <- maybe (pure (constExpr (Value tJsonb (DJsonb (JObject []))))) (\a -> resolve r a (Just tJsonb)) (slot 2)
  silent <- maybe (pure (constExpr (vBool False))) (\a -> resolve r a (Just tBool)) (slot 3)
  unless (tKind (exType target) `elem` [KJsonb, KUnknown] && tKind (exType path) `elem` [KJsonpath, KUnknown] && tKind (exType vars) `elem` [KJsonb, KUnknown] && tKind (exType silent) `elem` [KBool, KUnknown]) $
    throwIO (undefinedFunction ("function " ++ fName f ++ "(" ++ typeName (exType target) ++ ", " ++ typeName (exType path) ++ ") does not exist"))
  pure [target, path, vars, silent]

-- | Variables bound by a `vars` object (§5): member values, numbered as base object 1.
varsFrom :: Json -> String -> Maybe Item
varsFrom vj name = case vj of
  JObject kvs -> lookup (Just name) [(k, it) | (k, it) <- childrenOf (Item vj 1 0)] >>= \it -> case lookup name kvs of
    Just _ -> Just it
    Nothing -> Nothing
  _ -> Nothing

-- | Evaluate a jsonb_path_* call over evaluated arguments: Nothing for a SQL NULL result.
pathEval :: Meter -> String -> [Value] -> IO (Either SqlError [Json], [Json], Bool)
pathEval m fname vals = do
  let [tv, pv, vv, sv] = vals
      jp = case vDatum pv of
        DJsonpath p -> p
        _ -> error "jsonpath expected"
      vj = case vDatum vv of
        DJsonb j -> j
        _ -> JObject []
      ctx = case vDatum tv of
        DJsonb j -> j
        _ -> JNull
      silent = boolOf sv
  case vj of
    JObject _ -> pure ()
    _ -> throwIO (sqlError "22023" "\"vars\" argument is not an object")
  chargeCompile m jp
  let base = takeWhile (/= '_') fname
      isExists = "jsonb_path_exists" `isPrefixOf` fname
  let _ = base
  (r, items) <- runPath m jp ctx (PathRun silent isExists 2 (varsFrom vj))
  pure (r, items, silent)

pathCall :: Resolver -> FuncCall -> IO (Maybe Expression)
pathCall r f
  | fName f `notElem` pathFunctions || "jsonb_path_query" == stripTz (fName f) = pure Nothing
  | otherwise = do
      args <- placeArgs r f
      let fname = stripTz (fName f)
          rt = if fname `elem` ["jsonb_path_exists", "jsonb_path_match"] then tBool else tJsonb
      pure . Just . (\e -> e {exNode = NCall (fName f) args}) . mkExpr rt $ \m -> do
        operation m
        vals <- mapM (\a -> exRun a m) args
        if any isNull vals
          then pure (nullOf rt)
          else do
            (res, items, silent) <- pathEval m fname vals
            case res of
              Left er | not silent -> throwIO er
              _ -> pure ()
            -- one operator_eval per result item (jsonpath.md §7)
            chargeN m (fromIntegral (length items) * costOperatorEval)
            guard m
            let failed = either (const True) (const False) res
            case fname of
              "jsonb_path_exists" -> pure (if failed && silent then nullOf tBool else vBool (not (null items)))
              "jsonb_path_match" -> case items of
                [JBool b] -> pure (vBool b)
                [JNull] -> pure (nullOf tBool)
                _ | silent -> pure (nullOf tBool)
                  | otherwise -> throwIO (sqlError "22038" "single boolean result is expected")
              "jsonb_path_query_first" -> pure (case items of (j : _) -> Value tJsonb (DJsonb j); [] -> nullOf tJsonb)
              _ -> do
                let out = Value tJsonb (DJsonb (JArray items))
                -- the array nests each item one level deeper (json.md §6.4)
                either throwIO pure (checkJsonDepth (JArray items))
                -- a growth kernel: its result's payload, unless every argument is constant
                unless (all exConstant args) $ scalarInput m (payload out) >> guard m
                pure out
  where
    stripTz n = if "_tz" `isSuffixOfS` n then take (length n - 3) n else n
    isSuffixOfS a b = reverse a `isPrefixOf` reverse b

-- | `jsonb @? jsonpath` / `jsonb @@ jsonpath`: the silent exists / match with no vars (§6).
pathBinary :: Resolver -> String -> Expr -> Expr -> IO (Maybe Expression)
pathBinary r op a b
  | op `notElem` ["@?", "@@"] = pure Nothing
  | otherwise = do
      x <- resolve r a (Just tJsonb)
      y <- resolve r b (Just tJsonpath)
      unless (tKind (exType x) `elem` [KJsonb, KUnknown] && tKind (exType y) `elem` [KJsonpath, KUnknown]) $
        throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " " ++ op ++ " " ++ typeName (exType y)))
      pure . Just . (\e -> e {exNode = NCall op [x, y]}) . mkExpr tBool $ \m -> do
        operation m
        xv <- exRun x m
        yv <- exRun y m
        if isNull xv || isNull yv
          then pure (nullOf tBool)
          else do
            let jp = case vDatum yv of
                  DJsonpath p -> p
                  _ -> error "jsonpath expected"
                ctx = case vDatum xv of
                  DJsonb j -> j
                  _ -> JNull
            chargeCompile m jp
            (res, items) <- runPath m jp ctx (PathRun True (op == "@?") 1 (const Nothing))
            -- one operator_eval per produced item, like the jsonb_path_* kernels
            chargeN m (costOperatorEval * fromIntegral (length items))
            guard m
            let failed = either (const True) (const False) res
            pure $
              if op == "@?"
                then if failed then nullOf tBool else vBool (not (null items))
                else case items of
                  [JBool v] -> vBool v
                  _ -> nullOf tBool

-- | The jsonb_path_query generator (§5.2): its argument expressions and row producer.
pathSrf :: Resolver -> FuncCall -> IO (Maybe ([Expression], Meter -> [Value] -> ([Value] -> IO Bool) -> IO ()))
pathSrf r f
  | fName f `notElem` ["jsonb_path_query", "jsonb_path_query_tz"] = pure Nothing
  | otherwise = do
      args <- placeArgs r f
      pure . Just . (,) args $ \m vals emitRow ->
        unless (any isNull vals) $ do
          (res, items, silent) <- pathEval m "jsonb_path_query" vals
          case res of
            Left er | not silent -> throwIO er
            _ -> pure ()
          let go [] = pure ()
              go (j : rest) = do
                chargeN m costGeneratedRow
                guard m
                c <- emitRow [Value tJsonb (DJsonb j)]
                when c (go rest)
          go items

_unusedJPE :: (Int64, Integer, Integer, [Int])
_unusedJPE = (0, numerator (1 :: Rational), denominator (1 :: Rational), [])
