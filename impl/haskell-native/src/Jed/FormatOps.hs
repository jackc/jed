-- | Resolution of the data-type formatting functions (spec/design/formatting.md §1): to_char,
-- to_timestamp, to_date, to_number. The algorithms are Jed.Formatting / Jed.FormattingNum.
module Jed.FormatOps
  ( formatCall
  ) where

import Control.Exception (throwIO)
import Control.Monad (unless, when)
import Data.Int (Int64)
import Jed.Arrays (growthCharge)
import Jed.Ast
import Jed.Casts (throwR)
import Jed.Decimal (Decimal (..))
import Jed.Error
import Jed.Expr
import Jed.Formatting
import Jed.FormattingNum
import Jed.Functions (decPower)
import Jed.Gen.Costs
import Jed.Meter
import Jed.Render (renderFloat)
import Jed.Resolve (resolve)
import Jed.Types
import Jed.Value

formatCall :: Resolver -> FuncCall -> IO (Maybe Expression)
formatCall r f = case fName f of
  "to_char" -> Just <$> toChar
  "to_timestamp" -> Just <$> toTimestamp
  "to_date" -> Just <$> textPair tDate "to_date" (\_ a b -> vDate <$> throwR (toDateText a b))
  "to_number" -> Just <$> textPair tDecimal "to_number" (\m a b -> do
      res <- toNumberText (\ex -> decPower (Decimal 10 0) ex m) a b
      v <- throwR res
      pure (maybe (nullOf tDecimal) vDec v))
  _ -> pure Nothing
  where
    missing args = undefinedFunction ("function " ++ fName f ++ "(" ++ joinC (map (typeName . exType) args) ++ ") does not exist")
    joinC xs = case xs of
      [] -> ""
      _ -> foldr1 (\a b -> a ++ ", " ++ b) xs
    textOrNull v = if isNull v then Nothing else Just (textOf v)
    -- STRICT, one operator_eval; NULL in → NULL out
    kernel rt args body =
      (mkExpr rt $ \m -> do
          operation m
          vs <- mapM (\e -> exRun e m) args
          if any isNull vs then pure (nullOf rt) else body m vs)
        {exNode = NCall (fName f) args}
    toChar = do
      case fArgs f of
        [a, _] | isBareString a -> throwIO (sqlError "42725" "function to_char(unknown, unknown) is not unique")
        [_, _] -> pure ()
        _ -> throwIO (undefinedFunction "function to_char does not exist")
      x <- resolve r (head (fArgs f)) Nothing
      t <- resolve r (fArgs f !! 1) (Just tText)
      let args = [x, t]
      unless (tKind (exType t) `elem` [KText, KUnknown]) $ throwIO (missing args)
      let allConst = all exConstant args
          done m res = growthCharge m allConst (maybe (nullOf tText) vText res)
          k = tKind (exType x)
      case k of
        KTimestamp -> pure . kernel tText args $ \m [v, tv] -> throwR (toCharTimestamp (tsOf v) (textOf tv)) >>= done m
        KTimestamptz -> pure . kernel tText args $ \m [v, tv] -> do
          if null (textOf tv) || isInfiniteTs (tsOf v)
            then pure (nullOf tText)
            else do
              chargeN m costTimezone
              guard m
              throwR (toCharTimestamptz (mZone m) (tsOf v) (textOf tv)) >>= done m
        KInterval -> pure . kernel tText args $ \m [v, tv] ->
          let iv = intervalOf v
           in throwR (toCharInterval (fromIntegral (ivMonths iv)) (fromIntegral (ivDays iv)) (ivMicros iv) (textOf tv)) >>= done m
        _
          | isInteger (exType x) -> pure . kernel tText args $ \m [v, tv] ->
              throwR (toCharInt (fromIntegral (intOf v)) (k == KI64) (textOf tv)) >>= done m . Just . fromBytesIfNeeded
          | k == KDecimal -> pure . kernel tText args $ \m [v, tv] -> throwR (toCharDecimal (decOf v) (textOf tv)) >>= done m . Just
          | k `elem` [KF32, KF64] -> pure . kernel tText args $ \m [v, tv] -> throwR (toCharFloat (floatOf v) (k == KF32) (textOf tv)) >>= done m . Just
          | otherwise -> throwIO (missing args)
    fromBytesIfNeeded = id
    toTimestamp = case fArgs f of
      [a] -> do
        x <- resolve r a (Just tF64)
        unless (tKind (exType x) `elem` [KF64, KF32, KUnknown]) $ throwIO (missing [x])
        pure . kernel tTimestamptz [x] $ \_ [v] ->
          let d = floatOf v
           in vTs tTimestamptz <$> throwR (toTimestampFloat (renderFloat False d) d)
      [_, _] -> textPair tTimestamptz "to_timestamp" $ \m a b -> do
        (inst, zoned) <- throwR (toTimestampText (mZone m) a b)
        when zoned $ chargeN m costTimezone >> guard m
        pure (vTs tTimestamptz inst)
      _ -> throwIO (undefinedFunction "function to_timestamp does not exist")
    textPair rt name body = do
      when (length (fArgs f) /= 2) $ throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
      args <- mapM (\a -> resolve r a (Just tText)) (fArgs f)
      unless (all ((`elem` [KText, KUnknown]) . tKind . exType) args) $ throwIO (missing args)
      pure . kernel rt args $ \m [a, b] -> body m (textOf a) (textOf b)
    isBareString e = case e of
      Lit LString _ -> True
      _ -> False
    isInfiniteTs u = u == minBound || u == maxBound
    _ = textOrNull

tsOf :: Value -> Int64
tsOf v = case vDatum v of
  DTs u -> u
  _ -> 0

intervalOf :: Value -> Interval
intervalOf v = case vDatum v of
  DInterval iv -> iv
  _ -> Interval 0 0 0
