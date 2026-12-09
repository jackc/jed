-- | Writing through an automatically updatable view (spec/design/views.md §15).
--
-- A write through view @v@ is the equivalent statement on the table at the bottom of v's chain.
-- 'prepareViewWrite' validates the target (§15.3) and records one 'VLevel' per view, top first.
-- The DML executors then run against the base table, with a scope whose bindings are the view's
-- columns: each one is a /virtual/ binding (the resolver's 'rVirtual') that resolves the view's
-- select item, in the body's isolated scope, over the base row in the statement's frame. An
-- updatable column therefore resolves to the base column itself (the same NColumn the table path
-- would produce, so access paths and costs are the base statement's, §15.5); a read-only column
-- resolves its select item afresh at each reference, as if written in its place (§15.2).
module Jed.ViewWrite
  ( WKind (..)
  , VTarget (..)
  , VLevel (..)
  , prepareViewWrite
  , viewScope
  , viewFilters
  , viewChecks
  , runViewChecks
  , viewVisibility
  , runViewVisibility
  , viewSetDefault
  , viewDefaultExpr
  , andChain
  , follow
  , autoUpdatable
  ) where

import Control.Exception (throwIO)
import Control.Monad (forM, forM_, unless, when)
import Data.IORef
import qualified Data.IntMap.Strict as IM
import qualified Data.IntSet as IS
import Data.List (elemIndex)
import qualified Data.Map.Strict as M
import Data.Maybe (catMaybes, fromMaybe, isJust)
import Jed.Ast
import Jed.AstUtil
import Jed.Catalog
import Jed.Error
import Jed.Expr
import Jed.Meter
import Jed.Parser (parseExpression)
import Jed.Query
import Jed.Resolve
import Jed.Types
import Jed.Value

data WKind = WInsert | WUpdate | WDelete
  deriving (Eq)

verb :: WKind -> String
verb = \case
  WInsert -> "insert into"
  WUpdate -> "update"
  WDelete -> "delete from"

-- | What one view column is: a reference to column j of the level below, or a read-only item.
data LCol = LRef Int | LItem

-- | One view of the chain.
data VLevel = VLevel
  { vlView :: View
  , vlLabel :: Name -- ^ the label of the body's FROM item (its alias, else the relation's name)
  , vlAliases :: [Name] -- ^ the FROM item's column alias list over the level below
  , vlItems :: [Expr] -- ^ the select items, one per view column (a frozen star expanded)
  , vlCols :: [LCol]
  , vlFilter :: Maybe Expr
  , vlTypes :: [SqlType]
  , vlColls :: [Coll]
  }

data VTarget = VTarget
  { vtTable :: Table
  , vtLevels :: [VLevel] -- ^ top (the statement's target) first
  , vtTargets :: [Int] -- ^ the statement's targets as base columns
  , vtSetTargets :: [Int] -- ^ an ON CONFLICT DO UPDATE's SET targets as base columns
  , vtDefaults :: [(Int, (Name, Name, Maybe String))] -- ^ INSERT: base column → (view, column, default text), nearest the target first
  , vtCtx :: QCtx -- ^ the views' isolated context (§4.1)
  , vtTouched :: IORef IS.IntSet -- ^ the base columns resolution has referenced (EXPLAIN touched=)
  }

viewNames :: View -> [Name]
viewNames = map vcName . viewColumns

renamed :: [Name] -> [Name] -> [Name]
renamed names aliases = aliases ++ drop (length aliases) names

-- | The updatable shape of a stored body (§15.1): its select and single FROM table item.
shapeOf :: Snapshot -> Bool -> Statement -> Maybe (Select, Name, Maybe Name, [Name])
shapeOf snap checkCols st = case st of
  SSelect s -> sel s
  SQueryTail (SSelect s) ords Nothing Nothing -> sel s {selOrder = selOrder s ++ ords}
  _ -> Nothing
  where
    sel s
      | selDistinct s || not (null (selDistinctOn s)) || not (null (selGroup s)) || selHasGroup s = Nothing
      | isJust (selHaving s) || isJust (selLimit s) || isJust (selOffset s) = Nothing
      | any levelHas (map itemExpr (selItems s) ++ map oExpr (selOrder s)) = Nothing
      | [FTable qn alias cols] <- selFrom s
      , length qn == 1 || init qn == ["main"]
      , name <- last qn
      , name `notElem` catalogNames
      -- a materialized view is not an updatable base (materialized-views.md §6)
      , not (isMatview snap name)
      , isJust (lookupTable snap name) || M.member name (snViews snap) =
          let label = fromMaybe name alias
              plain = any (isPlain label . unwrapP . itemExpr) (selItems s)
           in if checkCols && not plain then Nothing else Just (s, name, alias, cols)
      | otherwise = Nothing
    isPlain label e = case e of
      ColName [_] -> True
      ColName [q, _] -> q == label
      Star [] -> True
      Star [q] -> q == label
      _ -> False
    levelHas e = not (null (collectAggregates e)) || hasWindow e
    hasWindow e = case e of
      WindowCall {} -> True
      Subquery _ -> False
      Exists _ -> False
      _ -> any hasWindow (children e)

-- | Automatically updatable with at least one updatable column (the CHECK OPTION requirement).
autoUpdatable :: Snapshot -> Statement -> Bool
autoUpdatable snap st = isJust (shapeOf snap True st)

unwrapP :: Expr -> Expr
unwrapP e = case e of
  Paren x -> unwrapP x
  Stored _ x -> unwrapP x
  _ -> e

notUpdatable :: WKind -> Name -> SqlError
notUpdatable k v = sqlError "55000" ("cannot " ++ verb k ++ " view \"" ++ v ++ "\"")

-- | The view a DML statement names, or Nothing when it names a table (or nothing: the table path
-- reports that).
targetView :: Snapshot -> QName -> Maybe View
targetView snap qn
  | length qn > 1 && head qn `notElem` ["main", "temp"] = Nothing -- an attached database holds no views
  | isJust (lookupTable snap (last qn)) = Nothing
  | otherwise = M.lookup (last qn) (snViews snap)

-- | Validate a write through a view (§15.3 steps 2–6) and build its chain; Nothing for a table
-- target. @targets@ are the statement's target view columns (Nothing: every view column, an
-- INSERT without a list); @setTargets@ an ON CONFLICT DO UPDATE's SET columns.
prepareViewWrite :: QCtx -> QName -> WKind -> Maybe [Name] -> [Name] -> IO (Maybe VTarget)
prepareViewWrite ctx qn kind targets setTargets = do
 when ((length qn == 1 || init qn == ["main"]) && isMatview snap (last qn)) $
   throwIO (sqlError "42809" ("cannot change materialized view \"" ++ last qn ++ "\""))
 case targetView snap qn of
  Nothing -> pure Nothing
  Just top -> do
    -- an unparsed view cannot be written through (unparsable-definitions.md §3.1)
    case viewQuery top of
      SUnparsed d -> throwIO (unparsedError d)
      _ -> pure ()
    let checkCols = kind /= WDelete
    -- 2. updatable for the statement's kind
    when (isNothingM (shapeOf snap checkCols (viewQuery top))) $ throwIO (notUpdatable kind (viewName top))
    -- 3. planned as a read of it would be: the body's errors and the nesting limits
    iso <- isolated
    _ <- planView iso top
    -- 4. the statement's targets against the view's output columns
    let topNames = viewNames top
    cur0 <-
      if not checkCols
        then pure []
        else case targets of
          Nothing -> pure [0 .. length topNames - 1]
          Just ts -> resolveTargets topNames ts (if kind == WInsert then "specified more than once" else "assigned more than once")
    setCur0 <- resolveTargets topNames setTargets "assigned more than once"
    -- 5. each view from the target down
    let walk v cur setCur acc = do
          (s, below, alias, cols) <- maybe (throwIO (notUpdatable kind (viewName v))) pure (shapeOf snap checkCols (viewQuery v))
          let label = fromMaybe below alias
              belowNames0 = case lookupTable snap below of
                Just t -> map colName (tblColumns t)
                Nothing -> maybe [] viewNames (M.lookup below (snViews snap))
              belowNames = renamed belowNames0 cols
              n = length (viewColumns v)
              items = take n (concatMap (expandStar label belowNames) (selItems s))
              lcols = map (lcolOf label belowNames) items
          p <- planView iso v
          let level = VLevel v label cols items lcols (selWhere s) (take n (plTypes p)) (take n (plColls p))
          when checkCols $ do
            let defaulted = if kind == WInsert then [i | (i, vc) <- zip [0 ..] (viewColumns v), isJust (vcDefault vc)] else []
                readOnly = [c | c <- cur ++ setCur ++ defaulted, c < length lcols, isItem (lcols !! c)]
            case readOnly of
              [] -> pure ()
              _ -> do
                let first = minimum readOnly
                throwIO (featureNotSupported ("cannot " ++ (if kind == WInsert then "insert into" else "update") ++ " column \"" ++ (viewNames v !! first) ++ "\" of view \"" ++ viewName v ++ "\""))
          let down = map (\c -> case lcols !! c of LRef j -> j; LItem -> c)
              cur' = if checkCols then down cur else cur
              setCur' = if checkCols then down setCur else setCur
              acc' = acc ++ [level]
          case lookupTable snap below of
            Just t -> pure (t, acc', cur', setCur')
            Nothing -> case M.lookup below (snViews snap) of
              Just bv -> walk bv cur' setCur' acc'
              Nothing -> throwIO (notUpdatable kind (viewName v))
    (t, levels, cur, setCur) <- walk top cur0 setCur0 []
    -- 6. two targets reaching one table column
    forM_ [cur, setCur] $ \list ->
      forM_ (zip [0 :: Int ..] list) $ \(i, c) ->
        when (c `elem` take i list) $ throwIO (sqlError "42701" ("column \"" ++ colName (tblColumns t !! c) ++ "\" assigned more than once"))
    let defaults =
          if kind /= WInsert
            then []
            else
              foldl
                (\acc (k, lv) ->
                    acc
                      ++ [ (b, (viewName (vlView lv), vcName vc, vcDefault vc))
                         | (c, vc) <- zip [0 ..] (viewColumns (vlView lv))
                         , isJust (vcDefault vc)
                         , Right b <- [follow levels k c]
                         , b `notElem` map fst acc
                         ])
                []
                (zip [0 ..] levels)
    touchedRef <- newIORef IS.empty
    pure (Just (VTarget t levels cur setCur defaults iso touchedRef))
  where
    snap = qcSnapshot ctx
    isNothingM = maybe True (const False)
    isolated = do
      inits <- newIORef []
      pure ctx {qcCtes = M.empty, qcOuter = Nothing, qcInits = inits}
    planView iso v = unmetered (qcMeter ctx) (planStatement iso (viewQuery v))
    isItem = \case
      LItem -> True
      _ -> False
    resolveTargets names ts dupMsg =
      foldl
        (\accM tn -> do
            acc <- accM
            idx <- maybe (throwIO (undefinedColumn ("column \"" ++ tn ++ "\" of relation \"" ++ last qn ++ "\" does not exist"))) pure (elemIndex tn names)
            when (idx `elem` acc) $ throwIO (sqlError "42701" ("column \"" ++ tn ++ "\" " ++ dupMsg))
            pure (acc ++ [idx]))
        (pure [])
        ts
    expandStar label belowNames it = case unwrapP (itemExpr it) of
      Star q | null q || q == [label] -> [ColName [label, n] | n <- belowNames]
      _ -> [itemExpr it]
    lcolOf label belowNames e = case unwrapP e of
      ColName [c] | Just j <- elemIndex c belowNames -> LRef j
      ColName [q, c] | q == label, Just j <- elemIndex c belowNames -> LRef j
      _ -> LItem

-- | Where view column @c@ of level @k@ leads: a base column, or Left for a read-only item.
follow :: [VLevel] -> Int -> Int -> Either () Int
follow levels k c
  | k >= length levels = Right c
  | otherwise = case vlCols (levels !! k) !! c of
      LRef j -> follow levels (k + 1) j
      LItem -> Left ()

-- | The names of level @k@ (the table at the bottom) as the body above sees them.
levelNames :: VTarget -> Int -> [Name]
levelNames vt k
  | k >= length (vtLevels vt) = map colName (tblColumns (vtTable vt))
  | otherwise = viewNames (vlView (vtLevels vt !! k))

-- | The bindings of level @k@ under @label@ with @names@, over the base row in @frame@: the table's
-- columns at the bottom, each view's columns (virtual) above it.
levelScope :: VTarget -> Frame -> Int -> Name -> [Name] -> IO ([Binding], IM.IntMap (IO Expression))
levelScope vt frame k label names
  | k >= length (vtLevels vt) = pure ([b {bName = n} | (b, n) <- zip (tableBindings (vtTable vt) (Just label)) names], IM.empty)
  | otherwise = do
      let lv = vtLevels vt !! k
      rb <- bodyResolver vt frame k
      let bs = [(binding [label] n ty) {bColl = collAsColumn c} | (n, ty, c) <- zip3 names (vlTypes lv) (vlColls lv)]
          virt = IM.fromList [(i, resolve rb it Nothing) | (i, it) <- zip [0 ..] (vlItems lv)]
      pure (bs, virt)

-- | The resolver of level @k@'s body: the level below under the body's label, isolated (§4.1).
bodyResolver :: VTarget -> Frame -> Int -> IO Resolver
bodyResolver vt frame k = do
  let lv = vtLevels vt !! k
      ctx = vtCtx vt
  (bs, virt) <- levelScope vt frame (k + 1) (vlLabel lv) (renamed (levelNames vt (k + 1)) (vlAliases lv))
  r <- newResolver (qcArgs ctx) bs frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  let observe = if k + 1 >= length (vtLevels vt) then \i -> modifyIORef' (vtTouched vt) (IS.insert i) else \_ -> pure ()
  pure r {rVirtual = virt, rTouchObserver = observe}

-- | The statement-level scope of the target view under its alias (or name), over @frame@.
viewScope :: VTarget -> Frame -> Maybe Name -> IO ([Binding], IM.IntMap (IO Expression))
viewScope vt frame alias =
  let top = vlView (head (vtLevels vt))
   in levelScope vt frame 0 (fromMaybe (viewName top) alias) (viewNames top)

-- | The views' WHERE clauses over @frame@, nearest the table first, each a cost-ordered filter
-- resolved in its body's scope (§15.2).
viewFilters :: VTarget -> Frame -> IO [Expression]
viewFilters vt frame = fmap catMaybes . forM (reverse [0 .. length (vtLevels vt) - 1]) $ \k ->
  forM (vlFilter (vtLevels vt !! k)) $ \w -> do
    rb <- bodyResolver vt frame k
    writeIORef (rFold rb) True
    e <- filterPredicate rb w
    when (exType e /= tBool) $ throwIO (typeMismatch "argument of WHERE must be type boolean")
    pure e

-- | A left-deep written AND over filters (each node one operator_eval, stopping at the first
-- conjunct that is not TRUE).
andChain :: [Expression] -> Maybe Expression
andChain [] = Nothing
andChain (x : xs) = Just (foldl node x xs)
  where
    node l r =
      (mkExpr tBool $ \m -> do
          operation m
          v <- exRun l m
          if isNull v || not (boolOf v) then pure v else exRun r m)
        {exNode = NAnd l r}

-- | The check-option checks (§15.6): each checked view's WHERE over the new row in @frame@, nearest
-- the table first.
viewChecks :: VTarget -> Frame -> IO [(Name, Expression)]
viewChecks vt frame = do
  let levels = vtLevels vt
      checked k =
        let lv = levels !! k
         in viewCheckOption (vlView lv) /= 0 || any (\a -> viewCheckOption (vlView (levels !! a)) == 2) [0 .. k - 1]
  fmap catMaybes . forM (reverse [0 .. length levels - 1]) $ \k -> do
    let lv = levels !! k
    case vlFilter lv of
      Just w | checked k -> do
        rb <- bodyResolver vt frame k
        e <- filterPredicate rb w
        pure (Just (viewName (vlView lv), e))
      _ -> pure Nothing

-- | The conflicting row's visibility through the chain (§15.7): every view's WHERE, checked or
-- not, nearest the table first.
viewVisibility :: VTarget -> Frame -> IO [(Name, Expression)]
viewVisibility vt frame = do
  let levels = vtLevels vt
  fmap catMaybes . forM (reverse [0 .. length levels - 1]) $ \k -> do
    let lv = levels !! k
    case vlFilter lv of
      Just w -> do
        rb <- bodyResolver vt frame k
        e <- filterPredicate rb w
        pure (Just (viewName (vlView lv), e))
      _ -> pure Nothing

runViewVisibility :: Meter -> Frame -> [(Name, Expression)] -> [Value] -> IO ()
runViewVisibility m frame checks row = unless (null checks) $ do
  setFrame frame row
  forM_ checks $ \(n, e) -> do
    v <- exRun e m
    unless (not (isNull v) && boolOf v) $ throwIO (sqlError "55000" ("conflicting row is not visible through view \"" ++ n ++ "\""))

runViewChecks :: Meter -> Frame -> [(Name, Expression)] -> [Value] -> IO ()
runViewChecks m frame checks row = unless (null checks) $ do
  setFrame frame row
  forM_ checks $ \(n, e) -> do
    v <- exRun e m
    unless (not (isNull v) && boolOf v) $ throwIO (sqlError "44000" ("new row violates check option for view \"" ++ n ++ "\""))

-- | A view column default's expression (§16.1); an unparsable default is XX003.
viewDefaultExpr :: Name -> Name -> String -> IO Expr
viewDefaultExpr view col txt = case parseExpression txt of
  Right e -> pure (Stored txt e)
  Left _ -> throwIO (sqlError "XX003" ("default of column \"" ++ col ++ "\" of view \"" ++ view ++ "\" cannot be parsed"))

-- | What @SET c = DEFAULT@ assigns through the target view: its own default for @c@, else NULL.
viewSetDefault :: VTarget -> Name -> IO Expr
viewSetDefault vt col = do
  let top = vlView (head (vtLevels vt))
  case [vc | vc <- viewColumns top, vcName vc == col] of
    (vc : _) | Just txt <- vcDefault vc -> viewDefaultExpr (viewName top) col txt
    _ -> pure (Lit LWord "null")
