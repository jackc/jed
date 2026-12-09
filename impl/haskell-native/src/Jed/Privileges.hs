-- | The session's privilege envelope (spec/design/session.md §5.3): a static preflight over the
-- unresolved statement that collects every (privilege, object) the statement needs — SELECT on the
-- relations it reads, INSERT/UPDATE/DELETE on its write target, EXECUTE on every named function it
-- calls (including the target's column defaults, CHECKs and generation expressions it makes the
-- engine evaluate) — and the DDL capability gate. A missing privilege is 42501.
module Jed.Privileges
  ( Envelope (..)
  , preflight
  ) where

import Control.Exception (throwIO)
import Control.Monad (forM_, unless, when)
import Data.Bits ((.&.))
import Data.Char (toLower)
import qualified Data.Map.Strict as M
import Data.Maybe (fromMaybe, isJust)
import Jed.Ast
import Jed.AstUtil
import Jed.Catalog
import Jed.Error
import Jed.Parser (parseExpression)

data Envelope = Envelope
  { enDefault :: [String] -- ^ lowercase table privileges granted on every table
  , enGrants :: [(String, [String])]
  , enRevokes :: [(String, [String])]
  , enAllowDdl :: Bool
  , enAllowTempDdl :: Bool -- ^ temp-table DDL (temp-tables.md §5); defaults to allow_ddl
  }

-- | Check the statement against the envelope; catalogNames are the built-in relations.
preflight :: Envelope -> [Name] -> Snapshot -> Statement -> IO ()
preflight env catalog snap stmt = do
  let gated = case stmt of
        SExplain inner@SCreateTable {} _ _ _ _ -> inner
        SExplain inner@SCreateMatview {} _ _ _ _ -> inner
        _ -> stmt
      tempOnly = tempDdl snap gated
  when (isDdl gated && not tempOnly && not (enAllowDdl env)) $ throwIO (sqlError "42501" "permission denied: schema changes are disabled for this session")
  when (isDdl gated && tempOnly && not (enAllowTempDdl env)) $ throwIO (sqlError "42501" "permission denied: temporary-table schema changes are disabled for this session")
  when (isDdl stmt && not tempOnly && not (enAllowDdl env)) $ throwIO (sqlError "42501" "permission denied: schema changes are disabled for this session")
  when (isDdl stmt && tempOnly && not (enAllowTempDdl env)) $ throwIO (sqlError "42501" "permission denied: temporary-table schema changes are disabled for this session")
  forM_ (needs catalog snap stmt) $ \(op, obj) ->
    unless (allowed env op obj) $
      throwIO (sqlError "42501" ("permission denied for " ++ (if op == "execute" then "function " else "table ") ++ displayName obj))

allowed :: Envelope -> String -> Name -> Bool
allowed env op obj =
  let granted = concat [ps | (o, ps) <- enGrants env, o == obj]
      revoked = concat [ps | (o, ps) <- enRevokes env, o == obj]
      base = if op == "execute" then True else op `elem` enDefault env
   in (base || op `elem` granted) && op `notElem` revoked

-- | DDL whose target is session-local temp state, governed by allow_temp_ddl.
tempDdl :: Snapshot -> Statement -> Bool
tempDdl snap st = case st of
  SCreateTable {} -> ctTemp st || take 1 (ctName st) == ["temp"] && length (ctName st) > 1
  SDropTable names _ _ -> not (null names) && all tempTarget names
  SCreateIndex {} -> tempTarget (ciTable st)
  SAlterTable qn _ _ _ -> tempTarget qn || (length qn == 1 && isTempView (last qn))
  SCreateView {} -> cvTemp st || take 1 (cvName st) == ["temp"] && length (cvName st) > 1
  SDropView names _ _ -> not (null names) && all (isTempView . last) names
  SDropIndex names _ _ -> not (null names) && all (\n -> any (\t -> tblTemp t && any ((== last n) . ixName) (tblIndexes t)) (M.elems (snTables snap))) names
  SDropSequence names _ _ -> not (null names) && all (\n -> maybe False (\q -> maybe False (isTempTable . fst) (seqOwner q)) (M.lookup (last n) (snSequences snap))) names
  _ -> False
  where
    -- the qualifier decides: temp.x is temp DDL, main.x and an attachment's table are not
    tempTarget qn = case qn of
      [q, _] -> q == "temp"
      _ -> isTempTable (last qn)
    isTempTable n = maybe False tblTemp (M.lookup n (snTables snap))
    isTempView n = not (M.member n (snTables snap)) && maybe False (\v -> viewFlags v .&. 4 /= 0) (M.lookup n (snViews snap))

isDdl :: Statement -> Bool
isDdl = \case
  SCreateTable {} -> True
  SDropTable {} -> True
  SCreateView {} -> True
  SDropView {} -> True
  SCreateMatview {} -> True
  SRefreshMatview {} -> True
  SDropMatview {} -> True
  SAlterMatview {} -> True
  SCreateSequence {} -> True
  SAlterSequence {} -> True
  SDropSequence {} -> True
  SCreateType {} -> True
  SCreateEnum {} -> True
  SCreateDomain {} -> True
  SAlterDomain {} -> True
  SDropDomain {} -> True
  SAlterTypeAddValue {} -> True
  SDropType {} -> True
  SCreateIndex {} -> True
  SDropIndex {} -> True
  SAlterTable {} -> True
  SAnalyze {} -> True
  SReindex {} -> True
  _ -> False

type Need = (String, Name)

-- | Every requirement, in a deterministic walk order.
needs :: [Name] -> Snapshot -> Statement -> [Need]
needs catalog snap = stmtNeeds []
  where
    isRelation n = M.member n (snTables snap) || M.member n (snViews snap) || n `elem` catalog

    stmtNeeds ctes st = case st of
      SSelect sel -> selectNeeds ctes sel
      SValues rows ords l o -> concatMap (exprsNeeds ctes) rows ++ concatMap (exprNeeds ctes . oExpr) ords ++ maybeNeeds ctes l ++ maybeNeeds ctes o
      SSetOp a b _ _ -> stmtNeeds ctes a ++ stmtNeeds ctes b
      SQueryTail b ords l o -> stmtNeeds ctes b ++ concatMap (exprNeeds ctes . oExpr) ords ++ maybeNeeds ctes l ++ maybeNeeds ctes o
      SWith recursive cs body ->
        let go acc [] = (acc, [])
            go acc (c : rest) =
              let visible = if recursive then cteName c : acc else acc
                  (final, more) = go (cteName c : acc) rest
               in (final, stmtNeeds visible (cteBody c) ++ more)
            (names, bodies) = go ctes cs
         in bodies ++ stmtNeeds names body
      SExplain inner _ _ _ _ -> stmtNeeds ctes inner
      -- WITH NO DATA never runs the query, so it needs nothing on what the query names
      SCreateTable {ctQuery = Just q} | ctWithData st -> stmtNeeds ctes q
      SCreateTable {ctQuery = Just _} -> []
      SCreateView {cvQuery = q} -> stmtNeeds ctes q
      -- a materialized view needs its body's privileges at creation, WITH NO DATA too; a refresh
      -- needs EXECUTE on the body's functions only (materialized-views.md §8)
      SCreateMatview _ _ _ q _ _ -> stmtNeeds ctes q
      SRefreshMatview qn _ _ -> case M.lookup (last qn) (snViews snap) of
        Just v | viewMaterialized v -> [nd | nd@("execute", _) <- stmtNeeds [] (viewQuery v)]
        _ -> []
      SInsert {} -> let xs = insertNeeds ctes st in xs ++ invokerWrite (relKey (insTable st)) False xs
      SUpdate {} -> let xs = updateNeeds ctes st in xs ++ invokerWrite (relKey (updTable st)) True xs
      SDelete {} -> let xs = deleteNeeds ctes st in xs ++ invokerWrite (relKey (delTable st)) True xs
      -- a view that stops being security_invoker becomes a definer view: the altering session must
      -- pass the owner check (views.md §9)
      SAlterTable qn _ actions _
        | Just v <- M.lookup (last qn) (snViews snap)
        , not (M.member (last qn) (snTables snap))
        , invoker v
        , any (\a -> (aaAction a == "set_option" && aaName a == Just "security_invoker" && maybe False (`elem` ["false", "off", "0", "no"]) (fmap (map toLower) (aaNewName a))) || (aaAction a == "reset_option" && aaName a == Just "security_invoker")) actions ->
            [nd | nd@("select", _) <- stmtNeeds [] (viewQuery v)]
      _ -> otherNeeds ctes st

    insertNeeds ctes st = case st of
      SInsert {} ->
        let t = relKey (insTable st)
            reads = case insConflict st of
              Just cf | not (null (cfColumns cf)) || isJust (cfConstraint cf) -> True
              _ -> False
            retReads = maybe False (any (readsColumn . itemExpr) . retItems) (insReturning st)
            upd = case insConflict st of
              Just cf | not (cfNothing cf) -> [("update", t)]
              _ -> []
         in [("insert", t)] ++ upd ++ [("select", t) | reads || retReads]
              ++ concatMap (exprsNeeds ctes) (insRows st) ++ maybe [] (stmtNeeds ctes) (insQuery st)
              ++ maybe [] (\cf -> concatMap (exprNeeds ctes . snd) (cfAssignments cf) ++ maybeNeeds ctes (cfWhere cf)) (insConflict st)
              ++ returningNeeds ctes (insReturning st) ++ targetNeedsWith (Just (firedDefaults st t)) t ++ viewDefaultNeeds t Nothing
      _ -> []
    updateNeeds ctes st = case st of
      SUpdate {} ->
        let t = relKey (updTable st)
            reads = maybe False readsColumn (updWhere st) || any (readsColumn . snd) (updAssignments st) || maybe False (any (readsColumn . itemExpr) . retItems) (updReturning st)
         in [("update", t)] ++ [("select", t) | reads]
              ++ concatMap (fromNeeds ctes) (updFrom st) ++ concatMap (exprNeeds ctes . snd) (updAssignments st) ++ maybeNeeds ctes (updWhere st)
              ++ returningNeeds ctes (updReturning st) ++ targetNeeds t ++ viewDefaultNeeds t (Just [c | (c, Default) <- updAssignments st])
      _ -> []
    deleteNeeds ctes st = case st of
      SDelete {} ->
        let t = relKey (delTable st)
            reads = maybe False readsColumn (delWhere st) || maybe False (any (readsColumn . itemExpr) . retItems) (delReturning st)
         in [("delete", t)] ++ [("select", t) | reads]
              ++ concatMap (fromNeeds ctes) (delUsing st) ++ maybeNeeds ctes (delWhere st) ++ returningNeeds ctes (delReturning st)
              ++ viewNeeds t
      _ -> []
    otherNeeds ctes st = case st of
      SMerge {} ->
        let t = relKey (mrgTable st)
            kinds = [k | w <- mrgWhens st, k <- case mwAction w of "update" -> ["update"]; "delete" -> ["delete"]; "insert" -> ["insert"]; _ -> []]
         in [(k, t) | k <- dedupe kinds] ++ [("select", t)] ++ fromNeeds ctes (mrgSource st) ++ exprNeeds ctes (mrgOn st)
              ++ concat [maybeNeeds ctes (mwCondition w) ++ concatMap (exprNeeds ctes . snd) (mwAssignments w) | w <- mrgWhens st]
              ++ returningNeeds ctes (mrgReturning st) ++ targetNeeds t
              ++ (if any ((== "insert") . mwAction) (mrgWhens st) then viewDefaultNeeds t Nothing else [])
              ++ viewDefaultNeeds t (Just [c | w <- mrgWhens st, (c, Default) <- mwAssignments w])
      SAnalyze qn _ -> [("select", last qn) | isRelation (last qn)]
      -- REINDEX TABLE / INDEX reads the target table
      SReindex "table" (Just qn) _ -> [("select", relKey qn) | isRelation (relKey qn)]
      SReindex "index" (Just qn) _ ->
        let owner = case qn of
              [db, n] | db `notElem` ["main", "temp"] -> [tblName t | (k, t) <- M.toList (snTables snap), take (length db + 1) k == attachKey db "", any ((== n) . ixName) (tblIndexes t)]
              _ -> [tblName t | t <- M.elems (implicitTables snap), any ((== last qn) . ixName) (tblIndexes t)]
         in [("select", o) | o <- take 1 owner]
      _ -> []

    -- the catalog expressions a write makes the engine evaluate (session.md §5.3)
    targetNeeds = targetNeedsWith Nothing
    -- an INSERT evaluates the defaults of the columns it omits or sets to DEFAULT
    firedDefaults st t = case M.lookup t (snTables snap) of
      Just tb ->
        let allCols = map colName (tblColumns tb)
            listed = if null (insColumns st) then allCols else insColumns st
            explicit = [c | row <- insRows st, (c, Default) <- zip listed (map unwrap row)]
            supplied = if isJust (insQuery st) || not (null (insRows st)) then take (maxWidth listed) listed else []
            maxWidth l = if null (insRows st) then length l else maximum (0 : map length (insRows st))
            conflictDefaults = case insConflict st of
              Just cf -> [c | (c, Default) <- map (\(c0, e) -> (c0, unwrap e)) (cfAssignments cf)]
              Nothing -> []
         in [c | c <- allCols, c `notElem` supplied] ++ explicit ++ conflictDefaults
      Nothing -> []
    targetNeedsWith fired t = case M.lookup t (snTables snap) of
      Nothing -> case M.lookup t (snViews snap) of
        Just v -> viewNeeds t ++ maybe [] (targetNeedsWith Nothing) (viewBase v)
        Nothing -> []
      Just tb ->
        concat [exprNeeds [] e | c <- tblColumns tb, maybe True (colName c `elem`) fired, Just (DefExpr _ e) <- [colDefault c]]
          ++ concat [exprNeeds [] (chkExpr c) | c <- tblChecks tb]
          ++ concat [exprNeeds [] e | c <- tblColumns tb, Just (_, e) <- [colGenerated c]]

    -- a read evaluates its table's virtual columns' functions, referenced or not (generated-columns.md §5.6)
    virtualNeeds n = case M.lookup n (snTables snap) of
      Just tb -> [nd | c <- tblColumns tb, colVirtual c, Just (_, e) <- [colGenerated c], nd@("execute", _) <- exprNeeds [] e]
      Nothing -> []
    -- a write through a view evaluates its chain's functions (views.md §15.4)
    viewNeeds t = case M.lookup t (snViews snap) of
      Just v | not (M.member t (snTables snap)) -> [nd | nd@("execute", _) <- stmtNeeds [] (viewQuery v)]
      _ -> []
    -- the view column defaults a write may apply (views.md §16.1): all for an INSERT, the
    -- assigned-DEFAULT columns for an UPDATE
    viewDefaultNeeds t which = case M.lookup t (snViews snap) of
      Just v | not (M.member t (snTables snap)) ->
        concat [ exprNeeds [] e
               | vc <- viewColumns v
               , maybe True (vcName vc `elem`) which
               , Just txt <- [vcDefault vc]
               , Right e <- [parseExpression txt]
               ]
      _ -> []
    invoker v = viewFlags v .&. 2 /= 0
    -- a write through a security_invoker view also needs, on its base relation, every privilege it
    -- needs on the view, plus SELECT there when the view's WHERE is evaluated (UPDATE / DELETE)
    invokerWrite t evaluatesWhere xs = case M.lookup t (snViews snap) of
      Just v | not (M.member t (snTables snap)) && invoker v, Just b <- viewBase v ->
        let ops = dedupe [op | (op, o) <- xs, o == t, op /= "execute"]
            whereSel = [("select", b) | evaluatesWhere, viewHasWhere v]
         in [(op, b) | op <- ops] ++ whereSel ++ maybe [] (\w -> [nd | nd <- exprNeeds [] w, fst nd /= "execute" || True]) (viewWhere v)
      _ -> []
    viewWhere v = case viewQuery v of
      SSelect sel -> selWhere sel
      SQueryTail (SSelect sel) _ _ _ -> selWhere sel
      _ -> Nothing
    viewHasWhere v = isJust (viewWhere v)
    viewBase v = case viewQuery v of
      SSelect sel | [FTable qn _ _] <- selFrom sel -> Just (last qn)
      SQueryTail (SSelect sel) _ _ _ | [FTable qn _ _] <- selFrom sel -> Just (last qn)
      _ -> Nothing

    returningNeeds ctes = maybe [] (\r -> concatMap (exprNeeds ctes . itemExpr) (retItems r))

    selectNeeds ctes sel =
      concatMap (fromNeeds ctes) (selFrom sel)
        ++ concatMap (exprNeeds ctes . itemExpr) (selItems sel)
        ++ maybeNeeds ctes (selWhere sel)
        ++ concatMap (exprNeeds ctes) (selGroup sel)
        ++ maybeNeeds ctes (selHaving sel)
        ++ concatMap (exprNeeds ctes . oExpr) (selOrder sel)
        ++ maybeNeeds ctes (selLimit sel)
        ++ maybeNeeds ctes (selOffset sel)
        ++ concatMap (exprNeeds ctes) (selDistinctOn sel)
        ++ concat [concatMap (exprNeeds ctes) (wsPartition w) ++ concatMap (exprNeeds ctes . oExpr) (wsOrder w) | (_, w) <- selWindows sel]

    fromNeeds ctes f = case f of
      FTable qn _ _
        | length qn == 1 && last qn `elem` ctes -> []
        -- an attached database's table: a relation under its key, never a view
        | [db, n0] <- qn, db `notElem` ["main", "temp"] -> [("select", attachKey db n0) | isRelation (attachKey db n0)]
        | otherwise ->
            let n = last qn
             in [("select", n) | isRelation n] ++ virtualNeeds n ++ case M.lookup n (snViews snap) of
                  -- a security_invoker view's body is checked against the reader too (views.md §9);
                  -- a definer view's body only for its functions
                  -- a materialized view's body is not run by a read (materialized-views.md §8)
                  Just v | viewMaterialized v -> []
                  Just v | not (M.member n (snTables snap)) && invoker v -> stmtNeeds [] (viewQuery v)
                  Just v -> [nd | nd@("execute", _) <- stmtNeeds [] (viewQuery v)]
                  Nothing -> []
      FJoin l r _ on _ _ -> fromNeeds ctes l ++ fromNeeds ctes r ++ maybeNeeds ctes on
      FDerived st _ _ _ -> stmtNeeds ctes st
      FFunction fc _ _ _ _ -> ("execute", map toLower (fName fc)) : concatMap (exprNeeds ctes) (fArgs fc)
      FGrouped inner _ _ -> fromNeeds ctes inner
      FJsonTable jt ->
        exprNeeds ctes (jtContext jt)
          ++ concatMap (exprNeeds ctes . jpValue) (jtPassing jt)
          ++ concatMap colNeeds (jtColumns jt)
        where
          colNeeds c = concat [exprNeeds ctes x | Just b <- [jcOnEmpty c, jcOnError c], Just x <- [jbValue b]] ++ concatMap colNeeds (jcChildren c)

    relKey qn = case qn of
      [db, n0] | db `notElem` ["main", "temp"] -> attachKey db n0
      _ -> last qn
    maybeNeeds ctes = maybe [] (exprNeeds ctes)
    exprsNeeds ctes = concatMap (exprNeeds ctes)

    exprNeeds ctes e0 = case e0 of
      Stored _ e -> exprNeeds ctes e
      Call f -> ("execute", fName f) : concatMap (exprNeeds ctes) (children e0)
      WindowCall f spec _ -> ("execute", fName f) : concatMap (exprNeeds ctes) (children e0) ++ windowNeeds ctes spec
      Subquery st -> stmtNeeds ctes st
      Exists st -> stmtNeeds ctes st
      In s vs (Just st) _ -> exprNeeds ctes s ++ concatMap (exprNeeds ctes) vs ++ stmtNeeds ctes st
      Quantified _ s _ a (Just st) -> exprNeeds ctes s ++ maybeNeeds ctes a ++ stmtNeeds ctes st
      ArrayCtor vs (Just st) -> concatMap (exprNeeds ctes) vs ++ stmtNeeds ctes st
      _ -> concatMap (exprNeeds ctes) (children e0)

    windowNeeds ctes spec = case spec of
      Just w -> concatMap (exprNeeds ctes) (wsPartition w) ++ concatMap (exprNeeds ctes . oExpr) (wsOrder w)
      Nothing -> []

    dedupe = foldr (\x acc -> if x `elem` acc then acc else x : acc) []

-- | Whether an expression reads a column of the row (a column reference, a star, or any subquery —
-- the conservative narrowing of session.md §5.3).
readsColumn :: Expr -> Bool
readsColumn e0 = case e0 of
  Stored _ e -> readsColumn e
  ColName _ -> True
  Star _ -> True
  Subquery _ -> True
  Exists _ -> True
  In _ _ (Just _) _ -> True
  Quantified _ _ _ _ (Just _) -> True
  ArrayCtor _ (Just _) -> True
  _ -> any readsColumn (children e0)

_unusedPriv :: Maybe Int -> Int
_unusedPriv = fromMaybe 0
