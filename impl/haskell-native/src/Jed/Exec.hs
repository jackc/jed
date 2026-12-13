-- | Statement execution: DDL, DML and transaction control over the single-writer snapshot model
-- (spec/design/transactions.md). A statement runs against the working snapshot and is
-- all-or-nothing: a failure leaves the snapshot as it was.
module Jed.Exec
  ( executeStatement
  , ExecResult (..)
  , pageSizeDefault
  , TxState (..)
  , newTxState
  ) where

import Control.Applicative ((<|>))
import Control.Exception (Exception, SomeException, catch, evaluate, throwIO)
import System.Mem.StableName (makeStableName)
import Jed.Statistics (collectColumn)
import Control.Monad (foldM, forM, forM_, join, unless, when)
import qualified Data.ByteString as B
import Data.IORef
import qualified Data.IntSet as IS
import Data.Int (Int64)
import Data.Bits (complement, (.&.), (.|.))
import Data.List (zip3, find, intercalate, isPrefixOf, nub, sortBy, sortOn)
import qualified Data.Map.Strict as M
import Data.Maybe (listToMaybe, fromJust, maybeToList, catMaybes, fromMaybe, isJust, isNothing, mapMaybe)
import Jed.Ast
import Jed.AstUtil
import Jed.Casts
import Jed.Catalog
import Jed.Compare
import Jed.Encoding
import Jed.Error
import Jed.Expr
import Jed.ForeignKey
import Jed.Gin
import Jed.Gist
import qualified Data.Set as S
import Jed.Gen.Costs
import Jed.Meter
import Jed.Env (envHost)
import Jed.Host (hostTypeNamed)
import Jed.Query
import Jed.Resolve
import Jed.Gen.Scalars (scalarFacts)
import Jed.Access (partialImplied, inventory, estimateCandidates, runAccess, scanEstimate, candidateDetail, Candidate (cSibling, cKind), AccessKind (..))
import Jed.Estimate (estCost, ENode (..), Est (..), Units (..), emptyEst, noUnits, leafNode, subqueryCost, conjunctsOf, satMulE, satAddE, repeatUnits, addUnits, opNodes, unitsCost, structEq)
import Jed.Join (keyTuple, fnv1a, hashWidth)
import Jed.Verbose (andChainSpell, filterSpell)
import Jed.Physical (whereContradiction, resolveIndexPredicates)
import Jed.Temporal (isClockDate, parseDate)
import Jed.Sequences
import Jed.Storage.Cell
import Jed.Payload (rowBytes)
import Jed.Pages (PageModel, commitPages)
import Jed.Storage.Leaf
import Jed.Storage.Tree
import Jed.Types
import Jed.Utf8 (encode, utf8Length)
import Jed.Value
import Jed.ViewWrite
import Jed.ViewRewrite
import Jed.Parser (parseExpression, parseStatement)
import qualified Data.IntMap.Strict as IM

data ExecResult = ExecResult {erNames :: [String], erTypes :: [SqlType], erRows :: [[Value]]}

-- | Session transaction state: Nothing = autocommit.
data TxState = TxState
  { txWorking :: IORef (Maybe Snapshot) -- ^ explicit block's working snapshot
  , txReadOnly :: IORef Bool
  , txFailed :: IORef Bool
  , txSavepoints :: IORef [(Name, Snapshot)]
  , txSavepointSeqs :: IORef [SeqHistory] -- ^ the currval/lastval history at each savepoint (transactions.md §11)
  , txSeqHistory :: IORef SeqHistory -- ^ the session's currval/lastval history
  , txClock :: IORef (Maybe Int64) -- ^ the transaction clock (entropy.md §1)
  }

newTxState :: IO TxState
newTxState = TxState <$> newIORef Nothing <*> newIORef False <*> newIORef False <*> newIORef [] <*> newIORef [] <*> newIORef (M.empty, Nothing) <*> newIORef Nothing

pageSizeDefault :: Int
pageSizeDefault = 8192

-- | Execute one statement against the committed snapshot reference and the session transaction.
executeStatement :: PageModel -> IORef Snapshot -> TxState -> (QCtx -> Hooks) -> Meter -> Statement -> [Value] -> IO ExecResult
executeStatement pages committed tx hooksFor meter stmt args = case stmt of
  STransaction action name ro -> transaction pages committed tx action name ro
  _ -> do
    working <- readIORef (txWorking tx)
    failed <- readIORef (txFailed tx)
    when (isJust working && failed) $ throwIO (sqlError "25P02" "current transaction is aborted, commands ignored until end of transaction block")
    base <- maybe (readIORef committed) pure working
    readOnly <- readIORef (txReadOnly tx)
    when (isJust working && readOnly && writes stmt) $ throwIO (sqlError "25006" "cannot execute statement in a read-only transaction")
    inits <- newIORef []
    deps <- newIORef []
    hist <- readIORef (txSeqHistory tx)
    seqs <- newIORef ((newSeqState hist) {ssReadOnly = isJust working && readOnly})
    ran <- newIORef []
    let ctx = QCtx base args meter M.empty Nothing hooksFor inits deps seqs Nothing Nothing [] [] Nothing False Nothing ran False False
    -- the statement's account opens holding the transaction's pending writes; after it succeeds
    -- they alone must fit the budget (memory.md §7.3)
    openPending meter (snapshotPending base)
    res <- (Right <$> (run ctx base >>= \r@(_, sn) -> pendingFits meter (snapshotPending sn) >> pure r)) `catch` \(e :: SqlError) -> pure (Left e)
    case res of
      Left e -> do
        when (isJust working) $ writeIORef (txFailed tx) True
        throwIO e
      Right (out, snap0) -> do
        sq <- readIORef seqs
        let snap' = applySequences sq snap0
        writeIORef (txSeqHistory tx) (ssHistory sq, ssLast sq)
        case working of
          Just _ -> writeIORef (txWorking tx) (Just snap')
          Nothing -> do
            -- the autocommit's pages are admitted against max_storage_bytes first (memory.md §8.3)
            commitPages pages base snap'
            applyOnCommit (publishStaging snap') >>= writeIORef committed
        pure out
  where
    run ctx base = do
      out <- runSt ctx base stmt
      -- the unpopulated gate (materialized-views.md §4), for a statement that executes
      let executes = case stmt of
            SExplain _ analyze _ _ _ -> analyze
            SCreateTable {ctQuery = Just _} -> ctWithData stmt
            SExplain SCreateMatview {} _ _ _ _ -> False
            SCreateView {} -> False
            SCreateMatview {} -> False
            SRefreshMatview {} -> False
            SAnalyze {} -> False
            _ -> True
      when executes $ readIORef (qcDeps ctx) >>= unpopulatedGate base
      pure out
    runSt ctx base st0 = case st0 of
      SWith recursive ctes primary | any (dmlBody . cteBody) ctes -> withStatement ctx base recursive ctes primary >>= stale base
      _ | isQueryStatement st0 -> do
        p <- planStatement ctx st0
        runInits ctx (qcMeter ctx)
        -- a WITH's result is drained before the cursor reads it (memory.md §5.1)
        rows <- (case st0 of SWith {} -> collectPlan; _ -> collectTop) p (qcMeter ctx)
        pure (ExecResult (plNames p) (plTypes p) rows, base)
      SExplain inner analyze verbose costs lane -> explain (\c -> runSt c base) ctx base inner analyze verbose costs lane
      SCreateTable {ctQuery = Just _} -> createTableAs ctx base st0
      SCreateTable {} -> scoped ctx (ctName st0) $ \c sn qn -> do
        forM_ (attachedOf base (ctName st0)) $ \_ -> do
          when (ctTemp st0) $ throwIO (syntaxError "cannot create temporary relation in non-temporary database")
          unless (relationTaken sn (last qn) && ctIfNotExists st0) $ attachmentTableNarrowings base st0
        createTable c sn st0 {ctName = qn}
      SDropTable names ifExists cascade -> foldScoped ctx names $ \sn qns -> dropTables sn qns ifExists cascade
      SInsert {} -> insert ctx base st0 >>= stale base
      SUpdate {} -> update ctx base st0 >>= stale base
      SDelete {} -> delete ctx base st0 >>= stale base
      SMerge {} -> merge ctx base st0 >>= stale base
      SWith recursive ctes primary -> withStatement ctx base recursive ctes primary >>= stale base
      SCreateIndex {} -> scoped ctx (ciTable st0) $ \c sn qn -> do
        forM_ (attachedOf base (ciTable st0)) $ \_ -> when (ciMethod st0 /= "btree") $
          throwIO (featureNotSupported ("access method " ++ ciMethod st0 ++ " is not supported on an attached database's table"))
        createIndex c sn st0 {ciTable = qn}
      SAlterTable qn0 ifExists actions viewOnly -> do
       let addsKind k = any (\a -> aaAction a == "add_constraint" && fmap conKind (aaConstraint a) == Just k) actions
           targetTemp = case qn0 of
             [q, _] -> q == "temp"
             _ -> maybe False tblTemp (lookupTable base (last qn0))
       forM_ (attachedOf base qn0) $ \_ -> do
         let no what = throwIO (featureNotSupported (what ++ " is not supported on an attached database's table"))
         when (addsKind "foreign_key") $ no "FOREIGN KEY"
         when (addsKind "exclude") $ no "EXCLUDE"
         forM_ [d | a <- actions, aaAction a == "add_column", Just d <- [aaColumn a]] $ \d ->
           attachmentTableNarrowings base (SCreateTable [] False False [d] [] Nothing [] Nothing True)
       scoped ctx qn0 $ \c sn qn -> do
        checkQualifier sn qn
        alterTable c sn (last qn) ifExists actions viewOnly
      SCreateView {cvName = qn} | Just _ <- attachedOf base qn -> throwIO (featureNotSupported "a view in an attached database is not supported")
      SCreateView {} -> scoped ctx [] $ \c sn _ -> createView c sn st0
      SCreateSequence qn _ _ | Just _ <- attachedOf base qn -> throwIO (featureNotSupported "a sequence in an attached database is not supported")
      SCreateType qn _ | Just _ <- attachedOf base qn -> throwIO (featureNotSupported "a type in an attached database is not supported")
      SCreateSequence qn ine opts -> (,) noRows <$> createSequence ctx base (last qn) ine opts
      SAlterSequence qn ie newName opts -> (,) noRows <$> alterSequence ctx base (last qn) ie newName opts
      SDropSequence names ie cascade -> (,) noRows <$> dropSequences base (map last names) ie cascade
      SCreateMatview {} -> createMatview ctx base st0
      SRefreshMatview qn conc wd -> (,) noRows <$> refreshMatview ctx base qn conc wd
      SDropMatview names ifExists cascade -> (,) noRows <$> dropMatviews base names ifExists cascade
      SAlterMatview qn ie acts -> (,) noRows <$> alterMatview ctx base qn ie acts
      SDropView names ifExists cascade -> do
        mapM_ (checkQualifier base) names
        (,) noRows <$> dropViews base (map last names) ifExists cascade
      -- a host type's name belongs to the environment (host-types.md §2)
      SCreateType qn _ | hostNamed (qcMeter ctx) (last qn) -> throwIO (sqlError "42710" ("type \"" ++ last qn ++ "\" already exists"))
      SCreateEnum qn _ | hostNamed (qcMeter ctx) (last qn) -> throwIO (sqlError "42710" ("type \"" ++ last qn ++ "\" already exists"))
      SCreateDomain qn _ _ _ | hostNamed (qcMeter ctx) (last qn) -> throwIO (sqlError "42710" ("type \"" ++ last qn ++ "\" already exists"))
      SDropType names _ _ | (n : _) <- filter (hostNamed (qcMeter ctx)) (map last names) -> throwIO (sqlError "2BP01" ("cannot drop type " ++ n ++ " because it is required by the database system"))
      SDropDomain names _ _ | (n : _) <- filter (hostNamed (qcMeter ctx)) (map last names) -> throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not a domain"))
      SAlterTypeAddValue qn _ _ _ | hostNamed (qcMeter ctx) (last qn) -> throwIO (sqlError "42809" ("\"" ++ last qn ++ "\" is not an enum"))
      SAlterDomain qn _ | hostNamed (qcMeter ctx) (last qn) -> throwIO (sqlError "42809" ("\"" ++ last qn ++ "\" is not a domain"))
      SCreateType qn fields -> (,) noRows <$> createType ctx base (last qn) fields
      SCreateEnum qn _ | Just _ <- attachedOf base qn -> throwIO (featureNotSupported "a type in an attached database is not supported")
      SCreateEnum qn labels -> (,) noRows <$> createEnum base (last qn) labels
      SAlterTypeAddValue qn ine new pos -> (,) noRows <$> addEnumValue base (last qn) ine new pos
      SCreateDomain qn _ _ _ | Just _ <- attachedOf base qn -> throwIO (featureNotSupported "a type in an attached database is not supported")
      SCreateDomain qn tn colls cons -> (,) noRows <$> createDomain ctx {qcSnapshot = base} base (last qn) tn colls cons
      SAlterDomain qn act -> (,) noRows <$> alterDomain ctx {qcSnapshot = base} base (last qn) act
      SDropDomain names ifExists cascade -> (,) noRows <$> dropDomains base (map last names) ifExists cascade
      SDropType names ifExists cascade -> (,) noRows <$> dropTypes base (map last names) ifExists cascade
      SDropIndex names ifExists cascade -> foldScoped ctx names $ \sn qns -> dropIndexes sn qns ifExists cascade
      SAnalyze qn0 cols -> scoped ctx qn0 $ \c sn qn -> analyzeTable c sn qn cols
      SReindex target name conc -> do
        inBlock <- isJust <$> readIORef (txWorking tx)
        when inBlock $ do
          when conc $ throwIO (sqlError "25001" "REINDEX CONCURRENTLY cannot run inside a transaction block")
          when (target `elem` ["database", "system"]) $ throwIO (sqlError "25001" ("REINDEX " ++ (if target == "system" then "SYSTEM" else "DATABASE") ++ " cannot run inside a transaction block"))
        case (target, name) of
          ("database", Just [db]) | Just _ <- attachedOf base [db, ""] -> scoped ctx [db, ""] $ \c sn _ -> reindex c sn target Nothing conc
          ("database", _) -> scoped ctx [] $ \c sn _ -> reindex c sn target name conc
          (_, Just qn0) | target `elem` ["table", "index"] -> scoped ctx qn0 $ \c sn qn -> do
            when (target == "table") $ checkQualifier sn qn
            reindex c sn target (Just qn) conc
          _ -> (,) noRows <$> reindex ctx base target name conc
      _ -> throwIO (featureNotSupported "statement is not implemented yet")
    noRows = ExecResult [] [] []
    stale b (res, snap') = (,) res <$> markStale b snap'
    -- a statement within one database's namespace (attached-databases.md §3): an attachment's
    -- object runs on that attachment alone (its qualifier dropped), anything else on the implicit
    -- databases with every attachment out of sight
    scoped c0 qn act = do
      sn' <- inScope (qcSnapshot c0) qn (\sn q -> act c0 {qcSnapshot = sn} sn q)
      pure (noRows, sn')
    foldScoped c0 names act = do
      let base0 = qcSnapshot c0
          groups = foldr (\qn acc -> case acc of
            ((k, qs) : rest) | k == attachedOf base0 qn -> (k, qn : qs) : rest
            _ -> (attachedOf base0 qn, [qn]) : acc) [] names
      sn' <- foldM (\sn (_, qns) -> inScope sn (head qns) (\sn1 _ -> act sn1 (map (scopeName sn) qns))) base0 groups
      pure (noRows, sn')

-- | A WITH with data-modifying parts (writable-cte.md): data-modifying CTEs run first, in list
-- order, each to completion on the working snapshot, their RETURNING rows buffered; query CTEs and
-- the primary plan against the pre-statement snapshot (the read pin).
withStatement :: QCtx -> Snapshot -> Bool -> [Cte] -> Statement -> IO (ExecResult, Snapshot)
withStatement ctx0 base recursive ctes primary = fst <$> withStatementE Nothing ctx0 base recursive ctes primary

-- | A top-level WITH with data-modifying parts. Under EXPLAIN (mode Just dry) it also renders the
-- WITH tree (explain.md §6): each definition in authored order — a data-modifying part always
-- materialized with its DML subtree — then the primary. A dry run plans every part without
-- writing: a part runs unmetered on a discarded snapshot only to learn its RETURNING shape.
withStatementE :: Maybe Bool -> QCtx -> Snapshot -> Bool -> [Cte] -> Statement -> IO ((ExecResult, Snapshot), Maybe ENode)
withStatementE mode ctx0 base recursive ctes primary = do
  forM_ (zip [0 :: Int ..] ctes) $ \(i, c) -> when (cteName c `elem` map cteName (take i ctes)) $ throwIO (sqlError "42712" ("WITH query name \"" ++ cteName c ++ "\" specified more than once"))
  seq0 <- readIORef (qcSeq ctx0)
  -- every foreign-key check of a data-modifying WITH waits for the end of the statement (§7)
  deferRef <- newIORef []
  let ownsDefer = any (dmlBody . cteBody) ctes && isNothing (qcFkDefer ctx0)
      ctx1 = if ownsDefer then ctx0 {qcFkDefer = Just deferRef} else ctx0
  ordered <- if recursive then either throwIO pure (recursiveCteOrder ctes) else pure (zip [0 :: Int ..] ctes)
  (ctx, working, partsRev) <- foldM step (ctx1, base, []) ordered
  let m = qcMeter ctx
      dry = mode == Just True
      explaining = isJust mode
  (out, primaryNode) <-
    if isDml primary
      then do
        node0 <- if explaining then Just <$> unmetered m (dmlExplain ctx {qcSnapshot = working} primary) else pure Nothing
        if dry
          then pure ((ExecResult [] [] [], working), node0)
          else do
            dp <- newDmlProbes
            r <- atStage m (Just (dpRoot dp)) (runDml ctx {qcProbes = if explaining then Just dp else Nothing} working primary)
            src <- readIORef (dpSource dp)
            pure (r, fmap (\n -> (attachDml False dp src n) {enProbe = Just (dpRoot dp)}) node0)
      else do
        p <- planStatement ctx primary
        if dry
          then pure ((ExecResult (plNames p) (plTypes p) [], working), plExplain p)
          else do
            runInits ctx m
            rows <- collectTop p m
            pure ((ExecResult (plNames p) (plTypes p) rows, working), plExplain p)
  when dry $ writeIORef (qcSeq ctx0) seq0
  when (ownsDefer && not dry) $ do
    queue <- reverse <$> readIORef deferRef
    mapM_ ($ snd out) queue
  let parts = map snd (sortOn fst partsRev)
      defNode c = case M.lookup (cteName c) (qcCtes ctx) of
        Just d -> do
          b <- plExplain (cdPlan d)
          let mat = cdMaterialized d || cdRecursive d
              be = enEst b
          pure (ENode ("CTE " ++ cteName c) (if cdRecursive d then "materialized; recursive" else if mat then "materialized" else "inlined") (Est (eRows be) (eLogical be) (if mat then eUnits be else noUnits)) [b | not (cdRefs d == 1 && isJust (cdInline d))], if mat && cdRefs d > 0 then eUnits be else noUnits)
        Nothing -> Nothing
      partNode (c, Just dn) = Just ((ENode ("CTE " ++ cteName c) "materialized" (enEst dn) [dn]) {enProbe = Nothing}, eUnits (enEst dn))
      partNode (c, Nothing) = defNode c
      tree = do
        pn <- primaryNode
        ds <- mapM partNode parts
        let pe = enEst pn
            extra = foldl addUnits noUnits (map snd ds)
        pure (ENode "WITH" ("ctes=" ++ show (length ctes)) (Est (eRows pe) (eLogical pe) (addUnits (eUnits pe) extra)) (map fst ds ++ [pn]))
  pure (out, if explaining then tree else Nothing)
  where
    isDml = dmlBody
    runDml c w st = case st of
      SInsert {} -> insert c w st
      SUpdate {} -> update c w st
      SDelete {} -> delete c w st
      SMerge {} -> merge c w st
      _ -> throwIO (featureNotSupported "statement is not implemented yet")
    refsAfter i name = refsInStatement name primary
      + sum [refsInStatement name (cteBody other) | (j, other) <- zip [0 ..] ctes, if recursive then j /= i else j > i]
    step (c, w, acc) (i, cte)
      | isDml (cteBody cte) = do
          let m = qcMeter c
              explaining = isJust mode
              dry = mode == Just True
          node0 <- if explaining then Just <$> unmetered m (dmlExplain c {qcSnapshot = w} (cteBody cte)) else pure Nothing
          dp <- newDmlProbes
          (res, w') <-
            if dry
              then returningShape (unmetered m (runDml c {qcSnapshot = w, qcShapeOnly = True} w (cteBody cte))) w
              else atStage m (Just (dpRoot dp)) (runDml c {qcProbes = if explaining then Just dp else Nothing} w (cteBody cte))
          src <- readIORef (dpSource dp)
          let node = fmap (\n -> (attachDml False dp src n) {enProbe = if dry then Nothing else Just (dpRoot dp)}) node0
          let hasReturning = case cteBody cte of
                SInsert {insReturning = r} -> isJust r
                SUpdate {updReturning = r} -> isJust r
                SDelete {delReturning = r} -> isJust r
                SMerge {mrgReturning = r} -> isJust r
                _ -> False
              names0 = if hasReturning then erNames res else []
              names = cteColumns cte ++ drop (length (cteColumns cte)) names0
          when (length (cteColumns cte) > length names0 && hasReturning) $ throwIO (sqlError "42P10" ("WITH query \"" ++ cteName cte ++ "\" has " ++ show (length names0) ++ " columns available but " ++ show (length (cteColumns cte)) ++ " columns specified"))
          rowsRef <- newIORef (Just (if dry then [] else erRows res))
          let colls = returningColls w (cteBody cte) (length (erTypes res))
              def = CteDef names (erTypes res) colls rowsRef (Plan names (erTypes res) colls (\_ _ -> pure ()) node False) (refsAfter i (cteName cte)) True Nothing False False 0
          pure (c {qcCtes = M.insert (cteName cte) def (qcCtes c)}, if dry then w else w', (i, (cte, Just (fromMaybe (ENode "" "" emptyEst []) node))) : acc)
      | otherwise = do
          c' <- addCteFor recursive c cte (refsAfter i (cteName cte))
          pure (c', w, (i, (cte, Nothing)) : acc)

newDmlProbes :: IO DmlProbes
newDmlProbes = DmlProbes <$> newProbe <*> newProbe <*> newProbe <*> newProbe <*> newIORef Nothing

dmlBody :: Statement -> Bool
dmlBody = \case
  SInsert {} -> True
  SUpdate {} -> True
  SDelete {} -> True
  SMerge {} -> True
  _ -> False

writes :: Statement -> Bool
writes = \case
  SExplain inner True _ _ _ -> writes inner
  SWith _ ctes primary -> any (writes . cteBody) ctes || writes primary
  SInsert {} -> True
  SUpdate {} -> True
  SDelete {} -> True
  SMerge {} -> True
  SCreateTable {} -> True
  SDropTable {} -> True
  SAlterTable {} -> True
  SCreateIndex {} -> True
  SDropIndex {} -> True
  SCreateSequence {} -> True
  SDropSequence {} -> True
  SAlterSequence {} -> True
  SCreateView {} -> True
  SDropView {} -> True
  SCreateMatview {} -> True
  SRefreshMatview {} -> True
  SDropMatview {} -> True
  SAlterMatview {} -> True
  SCreateType {} -> True
  SCreateEnum {} -> True
  SAlterTypeAddValue {} -> True
  SCreateDomain {} -> True
  SAlterDomain {} -> True
  SDropDomain {} -> True
  SDropType {} -> True
  SAnalyze {} -> True
  SReindex {} -> True
  SWith _ _ b -> writes b
  _ -> False

transaction :: PageModel -> IORef Snapshot -> TxState -> String -> Maybe Name -> Bool -> IO ExecResult
transaction pages committed tx action name ro = do
  working <- readIORef (txWorking tx)
  case action of
    "begin" -> do
      failed0 <- readIORef (txFailed tx)
      when (isJust working && failed0) $ throwIO (sqlError "25P02" "current transaction is aborted, commands ignored until end of transaction block")
      when (isJust working) $ throwIO (sqlError "25001" "there is already a transaction in progress")
      s <- readIORef committed
      writeIORef (txWorking tx) (Just s)
      writeIORef (txReadOnly tx) ro
      writeIORef (txFailed tx) False
      writeIORef (txSavepoints tx) []
      writeIORef (txSavepointSeqs tx) []
      pure noRows
    "commit" -> do
      failed <- readIORef (txFailed tx)
      readOnly <- readIORef (txReadOnly tx)
      case working of
        Just s | not failed -> do
          prev <- readIORef committed
          r <- (Right <$> (if readOnly then pure (publishStaging s) else commitPages pages prev s >> applyOnCommit (publishStaging s))) `catch` \(e :: SqlError) -> pure (Left e)
          case r of
            Right s' -> writeIORef committed s'
            Left e -> reset >> throwIO e
        _ -> pure ()
      reset
    "rollback" -> reset
    "savepoint" -> case working of
      Nothing -> throwIO (sqlError "25P01" "SAVEPOINT can only be used in transaction blocks")
      Just s -> do
        failed <- readIORef (txFailed tx)
        when failed $ throwIO (sqlError "25P02" "current transaction is aborted, commands ignored until end of transaction block")
        -- the frame shares the versions staged so far: a later rewrite cannot return them (§7.2)
        let s' = forgetStagedKeys s
        writeIORef (txWorking tx) (Just s')
        modifyIORef' (txSavepoints tx) (++ [(fromMaybe "" name, s')])
        h <- readIORef (txSeqHistory tx)
        modifyIORef' (txSavepointSeqs tx) (++ [h])
        pure noRows
    "release" -> case working of
      Nothing -> throwIO (sqlError "25P01" "RELEASE SAVEPOINT can only be used in transaction blocks")
      Just _ -> do
        failed <- readIORef (txFailed tx)
        when failed $ throwIO (sqlError "25P02" "current transaction is aborted, commands ignored until end of transaction block")
        sps <- readIORef (txSavepoints tx)
        case lastIndex (fromMaybe "" name) sps of
          Nothing -> do
            -- an unknown savepoint aborts the block
            writeIORef (txFailed tx) True
            throwIO (sqlError "3B001" ("savepoint \"" ++ fromMaybe "" name ++ "\" does not exist"))
          Just i -> writeIORef (txSavepoints tx) (take i sps) >> modifyIORef' (txSavepointSeqs tx) (take i) >> pure noRows
    "rollback_to" -> case working of
      Nothing -> throwIO (sqlError "25P01" "ROLLBACK TO SAVEPOINT can only be used in transaction blocks")
      Just _ -> do
        sps <- readIORef (txSavepoints tx)
        case lastIndex (fromMaybe "" name) sps of
          Nothing -> do
            writeIORef (txFailed tx) True
            throwIO (sqlError "3B001" ("savepoint \"" ++ fromMaybe "" name ++ "\" does not exist"))
          Just i -> do
            writeIORef (txSavepoints tx) (take (i + 1) sps)
            hs <- readIORef (txSavepointSeqs tx)
            when (i < length hs) $ writeIORef (txSeqHistory tx) (hs !! i)
            writeIORef (txSavepointSeqs tx) (take (i + 1) hs)
            writeIORef (txWorking tx) (Just (snd (sps !! i)))
            writeIORef (txFailed tx) False
            pure noRows
    _ -> throwIO (featureNotSupported "transaction command")
  where
    noRows = ExecResult [] [] []
    reset = do
      writeIORef (txWorking tx) Nothing
      writeIORef (txReadOnly tx) False
      writeIORef (txFailed tx) False
      writeIORef (txSavepoints tx) []
      writeIORef (txSavepointSeqs tx) []
      pure noRows
    lastIndex n sps = case [i | (i, (m, _)) <- zip [0 ..] sps, m == n] of
      [] -> Nothing
      is -> Just (last is)

-- EXPLAIN (explain.md) ------------------------------------------------------------------------------

isCtas :: Statement -> Bool
isCtas = \case
  SCreateTable {ctQuery = Just _} -> True
  SCreateMatview {} -> True
  _ -> False

explain :: (QCtx -> Statement -> IO (ExecResult, Snapshot)) -> QCtx -> Snapshot -> Statement -> Bool -> Bool -> Bool -> Bool -> IO (ExecResult, Snapshot)
explain runInner ctx base inner analyze verbose costs lane = do
  laneTag <- if lane then explainLane ctx inner else pure ""
  (rows0, snap') <-
    if analyze
      then do
        root <- newProbe
        mi <- profiledMeter (qcMeter ctx) root
        let ictx = ctx {qcMeter = mi}
            direct = isQueryStatement inner && not (writableWith inner)
        (node, r, snap1) <-
          if writableWith inner
            then do
              let SWith rec' ctes body = inner
              ((res, w), node) <- withStatementE (Just False) ictx base rec' ctes body
              aff <- readIORef (mAffected mi)
              w' <- markStale base w
              pure (node, if null (erNames res) then aff else fromIntegral (length (erRows res)), w')
          else if direct
            then do
              -- a read query: plan once, so the rendered nodes carry the probes execution charges
              p <- planStatement ictx inner
              runInits ictx mi
              rows <- collectPlan p mi
              -- EXPLAIN ANALYZE releases the analyzed result after counting it (memory.md §5.3)
              releaseRows mi "analyzed result" rows
              pure (plExplain p, fromIntegral (length rows), base)
            else do
              node0 <- unmetered (qcMeter ctx) (explainNode ctx inner)
              dp <- newDmlProbes
              (res, snap1) <- runInner ictx {qcProbes = Just dp} inner
              aff <- readIORef (mAffected mi)
              src <- readIORef (dpSource dp)
              let r = if null (erNames res) then aff else fromIntegral (length (erRows res))
                  node = fmap (attachDml (isCtas inner) dp src) node0
              pure (node, r, snap1)
        unless (null (qcArgs ctx)) $ paramCheck mi True (length (qcArgs ctx))
        c <- meterCost mi
        body <- maybe (pure []) (flattenActual 1) node
        let body' = case body of
              ((d, n, _) : rest) -> (d, n, c) : rest
              [] -> []
            rootEst = maybe emptyEst enEst node
            top = ENode "Analyze" ("cost=" ++ show c ++ " rows=" ++ show r) rootEst []
        -- CREATE TABLE IF NOT EXISTS over a taken name runs nothing and renders nothing
        pure (if isNothing node then [] else (0, top, c) : body', snap1)
      else do
        node <- explainNode ctx inner
        -- A generic EXPLAIN has no values. A bound one checks the entire statement
        -- after planning all parts, including expressions absent from its plan tree.
        unless (null (qcArgs ctx)) $ paramCheck (qcMeter ctx) True (length (qcArgs ctx))
        rows <- maybe (pure []) (flattenActual 0) node
        pure (rows, base)
  let m = qcMeter ctx
  out <- forM rows0 $ \(d, n, act) -> do
    -- the per-row charge is unguarded: a budget that is never exceeded adds no guard (memory.md §2)
    charge m costRowProduced
    let vd = fromMaybe (enDetail n) (enVerbose n)
        withOutput x = case enOutput n of
          Just o -> if x == "-" then o else x ++ "; " ++ o
          _ -> x
        detail = if verbose then withOutput vd else enDetail n
        base' = [vInt tI32 (fromIntegral d), vText (enLabel n), vText detail]
        est = [vInt64 (eRows (enEst n)), vInt64 (estCost (enEst n))]
    let row = base' ++ (if costs then est else []) ++ (if analyze then [vInt64 act] else []) ++ (if lane then [vText laneTag] else [])
    -- each EXPLAIN output row is a buffered result row (memory.md §5.1)
    when (memActive m) $ admitBytes m "explain row" (rowBytes row)
    pure row
  let names = ["depth", "node", "detail"] ++ (if costs then ["est_rows", "est_cost"] else []) ++ (if analyze then ["actual_cost"] else []) ++ (if lane then ["lane"] else [])
      types = [tI32, tText, tText] ++ (if costs then [tI64, tI64] else []) ++ (if analyze then [tI64] else []) ++ (if lane then [tText] else [])
  pure (ExecResult names types out, snap')

-- | A DML root's rendered children take the executed stages: an INSERT … SELECT's source plan as
-- run, an UPDATE/DELETE target's Filter and Scan.
attachDml :: Bool -> DmlProbes -> Maybe ENode -> ENode -> ENode
attachDml ctas dp src n
  | take 7 (enLabel n) == "Insert ", Just s <- src, [_] <- enKids n = n {enKids = [s]}
  | ctas, Just s <- src = s
  | any (\p -> take (length p) (enLabel n) == p) ["Update ", "Delete "] = n {enKids = map target (enKids n)}
  | take 6 (enLabel n) == "Merge " = case enKids n of
      (loop : rest) ->
        let loop' = case enKids loop of
              [srcK, scanK] -> loop {enProbe = Just (dpFilter dp), enKids = [fromMaybe srcK src, scanK {enProbe = Just (dpScan dp)}]}
              _ -> loop {enProbe = Just (dpFilter dp)}
         in n {enKids = loop' : [k {enProbe = Just (dpFull dp)} | k <- rest]}
      [] -> n
  | otherwise = n
  where
    target k
      | enLabel k == "Filter" = k {enProbe = Just (dpFilter dp), enKids = map target (enKids k)}
      | take 5 (enLabel k) == "Scan " = k {enProbe = Just (dpScan dp)}
      | otherwise = k

writableWith :: Statement -> Bool
writableWith = \case
  SWith _ ctes primary -> dmlBody primary || any (dmlBody . cteBody) ctes
  _ -> False

-- | Pre-order rows with each node's inclusive actual cost: its own probe plus its children's.
flattenActual :: Int -> ENode -> IO [(Int, ENode, Int64)]
flattenActual depth root = snd <$> visit 0 depth root
  where
    -- The checkpoint at each join includes the independent inputs of
    -- later steps (cost_plan_join_fixed_explain.test). Carry that work
    -- down the left spine for display only. Each parent still counts
    -- the corresponding scan exactly once.
    visit ahead d n = do
      kids <- case (enPreloadedInner n, enKids n) of
        (Just ready, [outer, inner]) -> do
          right <- visit 0 (d + 1) inner
          left <- visit (if ready then satAdd ahead (fst right) else ahead) (d + 1) outer
          pure [left, right]
        _ -> mapM (visit 0 (d + 1)) (enKids n)
      own <- maybe (pure 0) readIORef (enProbe n)
      extra <- mapM readIORef (enExtra n)
      let total = foldl satAdd own (extra ++ map fst kids)
          actual = if isJust (enPreloadedInner n) then satAdd total ahead else total
      pure (total, (d, n, actual) : concatMap snd kids)

-- | The statement-wide execution lane (explain.md §4): a write is buffered; a top-level WITH or
-- set operation is deferred; a bounded pull scan streams; everything else is buffered.
explainLane :: QCtx -> Statement -> IO String
explainLane ctx inner
  | writes inner || writableWith inner || advancesSequence inner = pure "buffered"
  | otherwise = case inner of
      SWith {} -> pure "deferred"
      SSetOp {} -> pure "deferred"
      _ | isQueryStatement inner -> do
            p <- unmetered (qcMeter ctx) (planStatement ctx {qcArgs = qcArgs ctx ++ replicate 64 unboundParam} inner)
            pure (if plStreaming p then "streaming" else "buffered")
      _ -> pure "buffered"

-- | A SELECT whose list or WHERE calls nextval/setval is a public write (explain.md §4).
advancesSequence :: Statement -> Bool
advancesSequence = \case
  SSelect sel -> any calls (map itemExpr (selItems sel) ++ maybe [] pure (selWhere sel))
  _ -> False
  where
    calls e = case unwrap e of
      Call f | fName f `elem` ["nextval", "setval"] -> True
      x -> any calls (children x)

-- | The plan EXPLAIN renders for an inner statement, planned without executing (explain.md §1).
explainNode :: QCtx -> Statement -> IO (Maybe ENode)
explainNode ctx inner = do
  -- parameters without values are planned unbound (estimator.md §6.1 probe)
  let probeArgs = qcArgs ctx ++ replicate 64 unboundParam
      pctx = ctx {qcArgs = probeArgs}
  if isCtas inner
    then do
      let (qn, q, ine) = case inner of
            SCreateMatview qn' ine' _ q' _ _ -> (qn', q', ine')
            _ -> (ctName inner, fromMaybe (SValues [] [] Nothing Nothing) (ctQuery inner), ctIfNotExists inner)
          name = last qn
      when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("relation name \"" ++ name ++ "\" is reserved"))
      node <- explainNode ctx q
      if relationTaken (qcSnapshot ctx) name
        then if ine then pure Nothing else throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
        else pure node
    else if writableWith inner
      then do
        let SWith rec' ctes body = inner
        (_, node) <- withStatementE (Just True) pctx (qcSnapshot ctx) rec' ctes body
        maybe (throwIO (featureNotSupported "EXPLAIN of this plan shape is not implemented yet")) (pure . Just) node
    else if isQueryStatement inner
      then do
        p <- planStatement pctx inner
        Just <$> maybe (throwIO (featureNotSupported "EXPLAIN of this plan shape is not implemented yet")) pure (plExplain p)
      else Just <$> dmlExplain pctx inner

-- DDL --------------------------------------------------------------------------------------------

-- | CREATE TABLE … AS / SELECT … INTO (create-table-as.md §3): the query's output columns, then the
-- rows of the INSERT … SELECT that fills it.
createTableAs :: QCtx -> Snapshot -> Statement -> IO (ExecResult, Snapshot)
createTableAs ctx snap st = do
  let name = last (ctName st)
      Just q = ctQuery st
  -- a target in an attached database: named in its own namespace, stored under its key
  case ctName st of
    [db, _] | db `notElem` ["main", "temp"], db `notElem` snAttached snap -> throwIO (undefinedTable ("database \"" ++ db ++ "\" is not attached"))
    _ -> pure ()
  let attached = attachedOf snap (ctName st)
      nameSnap = maybe snap (`projectDb` snap) attached
      key = maybe name (`attachKey` name) attached
      target = ctName st
  when (isJust attached && ctTemp st) $ throwIO (syntaxError "cannot create temporary relation in non-temporary database")
  when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("relation name \"" ++ name ++ "\" is reserved"))
  let writable = case q of
        SWith _ ctes _ -> any (dmlBody . cteBody) ctes
        _ -> False
  -- 3. the query's analysis (its errors come before the name check); a data-modifying WITH is the
  -- statement's writable WITH (§1), run here with its body as the primary
  (p, preRun) <-
    if writable && ctWithData st && not (relationTaken nameSnap name)
      then do
        let SWith rec' ctes body = q
        ((res, w), node) <- withStatementE (fmap (const False) (qcProbes ctx)) ctx snap rec' ctes body
        forM_ (qcProbes ctx) $ \dp -> writeIORef (dpSource dp) node
        pure (Plan (erNames res) (erTypes res) (map (const collNone) (erTypes res)) (\_ _ -> pure ()) Nothing False, Just (erRows res, w))
      else if writable
        then do
          -- WITH NO DATA (or a taken name): the output columns only, from the query's analysis; no
          -- part of the query runs (create-table-as.md §3)
          let SWith rec' ctes body = q
          discard <- newIORef []
          ((res, _), _) <- unmetered (qcMeter ctx) (withStatementE (Just True) ctx {qcFkDefer = Just discard} snap rec' ctes body)
          pure (Plan (erNames res) (erTypes res) (map (const collNone) (erTypes res)) (\_ _ -> pure ()) Nothing False, Nothing)
        else do
          inits <- newIORef []
          p0 <- planStatement ctx {qcInits = inits} q
          pure (p0, Nothing)
  if relationTaken nameSnap name
    then if ctIfNotExists st then pure (ExecResult [] [] [], snap) else throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
    else do
      -- 5. the columns
      forM_ (zip (plNames p) (plColls p)) $ \(n, c) -> when (cConflict c) $ throwIO (sqlError "42P22" ("no collation was derived for column \"" ++ n ++ "\" with collatable type text"))
      when (length (ctColumnNames st) > length (plNames p)) $ throwIO (syntaxError "too many column names were specified")
      when (isJust (ctOnCommit st) && not (ctTemp st)) $ throwIO (sqlError "42P16" "ON COMMIT can only be used on temporary tables")
      let names = ctColumnNames st ++ drop (length (ctColumnNames st)) (plNames p)
      forM_ (zip [0 :: Int ..] names) $ \(i, n) -> when (n `elem` take i names) $ throwIO (sqlError "42701" ("column \"" ++ n ++ "\" specified more than once"))
      cols <- forM (zip3 names (plTypes p) (plColls p)) $ \(n, t0, c) -> do
        -- an array keeps its element typmod (create-table-as.md §2)
        let t = if tKind t0 == KUnknown then tText else t0
        when (tKind t == KRecord) $ throwIO (sqlError "42P16" ("column \"" ++ n ++ "\" has pseudo-type record"))
        when (tKind t == KArray && fmap tKind (tElement t) == Just KRecord) $ throwIO (sqlError "42P16" ("column \"" ++ n ++ "\" has pseudo-type record[]"))
        storable t
        when (tKind t == KArray && fmap tKind (tElement t) `elem` [Just KArray, Just KRange]) $ throwIO (featureNotSupported ("column type " ++ typeName t ++ " is not supported"))
        pure (Column n t False Nothing 0 (fromMaybe "C" (cName c)) Nothing False)
      isTemp <- createsTemp st
      let t = Table key cols [] [] (emptyTree pageSizeDefault (tableCodec (map colType cols) [])) 0 [] [] [] M.empty isTemp (onCommitCode st) 0 M.empty
      let snap1 = putTable t (maybe snap snd preRun)
      if not (ctWithData st)
        then pure (ExecResult [] [] [], snap1)
        else writeIORef (mAffected (qcMeter ctx)) 0 >> case preRun of
         Just (rows, _) -> do
          let ins = SInsert target [] [] Nothing False Nothing Nothing Nothing Nothing
          insertWith ctx {qcSnapshot = snap1} snap1 (tableScope t) t ins (\emit -> mapM_ emit rows)
         Nothing -> do
          (_, snap2) <- insert ctx {qcSnapshot = snap1} snap1 (SInsert target [] [] (Just q) False Nothing Nothing Nothing Nothing)
          pure (ExecResult [] [] [], snap2)

-- | A column's frozen collation (collation.md §1/§5): only text (or text[]) takes one (42804), and it
-- must be loaded (42704).
columnCollation :: QCtx -> Name -> SqlType -> Maybe Name -> IO String
columnCollation ctx n t mc = case mc of
  Nothing -> pure "C"
  Just c -> do
    let collatableT = collatable t
    unless collatableT $ throwIO (sqlError "42804" ("collations are not supported by type " ++ typeName t))
    _ <- either throwIO pure (envCollationM (qcMeter ctx) c)
    let _ = n
    pure (if c == "default" then "C" else c)

storable :: SqlType -> IO ()
storable t = when (tKind t `elem` [KUnknown, KRecord]) $ throwIO (featureNotSupported ("type " ++ typeName t ++ " is not storable"))

createTable :: QCtx -> Snapshot -> Statement -> IO Snapshot
createTable ctx snap st = do
  let name = last (ctName st)
  if relationTaken snap name
    then if ctIfNotExists st then pure snap else throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
    else do
      when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("relation name \"" ++ name ++ "\" is reserved"))
      isTemp <- createsTemp st
      when (isJust (ctOnCommit st) && not isTemp) $ throwIO (sqlError "42P16" "ON COMMIT can only be used on temporary tables")
      when (isJust (ctQuery st)) $ throwIO (featureNotSupported "CREATE TABLE AS is not implemented yet")
      frame <- newFrame
      r <- newResolver (qcArgs ctx) [] frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
      let defs = ctColumns st
      forM_ (zip [0 :: Int ..] defs) $ \(i, d) -> when (cdName d `elem` map cdName (take i defs)) $ throwIO (sqlError "42701" ("column \"" ++ cdName d ++ "\" specified more than once"))
      snapRef <- newIORef snap
      let reserved = [n | c <- ctConstraints st ++ concatMap cdConstraints defs, conKind c `elem` ["unique", "exclude"], Just n <- [conName c]]
      cols <- forM (zip [0 :: Int ..] defs) $ \(ci, d) -> do
        serial <- serialType (cdType d)
        t <- maybe (resolveType r (cdType d)) pure serial
        storable t
        coll <- columnCollation ctx (cdName d) t (cdCollation d)
        let cons = cdConstraints d
            notNull0 = any ((== "not_null") . conKind) cons || any ((== "primary_key") . conKind) cons
            defaults = [e | c <- cons, conKind c == "default", Just e <- [conExpr c]]
        when (length defaults > 1) $ throwIO (syntaxError ("multiple default values specified for column \"" ++ cdName d ++ "\""))
        case (serial, cdIdentity d) of
          (Nothing, Nothing) -> do
            dflt <- case defaults of
              [e] -> Just <$> columnDefault r e t
              _ -> pure Nothing
            pure (Column (cdName d) t notNull0 dflt 0 coll Nothing False)
          _ -> do
            when (not (null defaults) || (isJust serial && isJust (cdIdentity d))) $ throwIO (syntaxError ("multiple default values specified for column \"" ++ cdName d ++ "\" of table \"" ++ name ++ "\""))
            unless (isInteger t && isNothing (tDomain t)) $ throwIO (sqlError "22023" "identity column type must be smallint, integer, or bigint")
            cur <- readIORef snapRef
            let explicitName = cdIdentity d >>= idSequenceName
                seqN = fromMaybe (autoNameReserved cur name (cdName d) "seq" (name : reserved)) explicitName
            when (isJust explicitName && take 4 seqN == "jed_") $ throwIO (sqlError "42939" ("sequence name \"" ++ seqN ++ "\" is reserved"))
            when (seqN == name || relationTaken cur seqN) $ throwIO (sqlError "42P07" ("relation \"" ++ seqN ++ "\" already exists"))
            let opts = maybe [] idOptions (cdIdentity d) ++ [SeqOption "as" Nothing (Just (plainType (typeName t)))]
            def0 <- sequenceDefinition (resolveType r) seqN Nothing opts
            let sq = def0 {seqOwner = Just (name, ci)}
            writeIORef snapRef cur {snSequences = M.insert seqN sq (snSequences cur)}
            seqInstall (qcSeq ctx) sq
            let (txt, ex) = defaultNextval seqN
                ident = maybe 0 (\i -> if idAlways i then 2 else 1) (cdIdentity d)
            pure (Column (cdName d) t True (Just (DefExpr txt ex)) ident coll Nothing False)
      snap1 <- readIORef snapRef
      cols <- generatedColumns ctx name defs cols
      let tableCons = ctConstraints st ++ concat [[c {conColumns = [cdName d]} | c <- cdConstraints d, conKind c `elem` ["primary_key", "unique", "check"]] | d <- defs]
          pks = [c | c <- tableCons, conKind c == "primary_key"]
          namedCons = [(n, conKind c) | c <- ctConstraints st ++ concatMap cdConstraints defs, Just n <- [conName c]]
          indexBacked k = k `elem` ["unique", "primary_key", "exclude"]
      -- constraint names share one namespace per table; two index-backed ones collide as relations (42P07)
      forM_ [n | (i, (n, k)) <- zip [0 :: Int ..] namedCons, (n', k') <- take i namedCons, n' == n, not (indexBacked k && indexBacked k')] $ \n ->
        throwIO (sqlError "42710" ("constraint \"" ++ n ++ "\" for relation \"" ++ name ++ "\" already exists"))
      -- an index-backed constraint names a relation, so jed_ names are reserved
      forM_ [n | (n, k) <- namedCons, indexBacked k, take 4 n == "jed_"] $ \n ->
        throwIO (sqlError "42939" ("relation name \"" ++ n ++ "\" is reserved"))
      let fkCons = ctConstraints st ++ concat [[c {conColumns = [cdName d]} | c <- cdConstraints d, conKind c == "foreign_key"] | d <- defs]
      mapM_ (virtualConstraintGuard cols) (tableCons ++ [c | c <- fkCons, c `notElem` tableCons])
      when (length pks > 1) $ throwIO (sqlError "42P16" ("multiple primary keys for table \"" ++ name ++ "\" are not allowed"))
      pk <- case pks of
        [c] -> mapM (columnOrdinal cols) (conColumns c)
        _ -> pure []
      when (length (nub pk) /= length pk) $ throwIO (sqlError "42701" "column appears twice in primary key constraint")
      let cols' = [if i `elem` pk then c {colNotNull = True} else c | (i, c) <- zip [0 ..] cols]
          types = map colType cols'
      forM_ pk $ \o -> unless (keyable (types !! o) && indexable (types !! o)) $ throwIO (featureNotSupported ("primary key of type " ++ typeName (types !! o) ++ " is not supported"))
      let snap = snap1
          tbl0 = Table name cols' pk [] (emptyTree pageSizeDefault (tableCodec types pk)) 0 [] [] [] M.empty isTemp (onCommitCode st) 0 M.empty
      -- UNIQUE constraints become unique indexes (constraints.md §5)
      tbl1 <-
        foldM
          ( \t c ->
              if conKind c /= "unique"
                then pure t
                else do
                  ords <- mapM (columnOrdinal cols') (conColumns c)
                  forM_ [n | (i, n) <- zip [0 :: Int ..] (conColumns c), n `elem` take i (conColumns c)] $ \n ->
                    throwIO (sqlError "42701" ("column \"" ++ n ++ "\" appears twice in unique constraint"))
                  -- a type with no equality is no key (host-types.md §2.3, json.md §5)
                  forM_ ords $ \o -> unless (indexable (types !! o)) $ throwIO (featureNotSupported ("type " ++ typeName (types !! o) ++ " is not indexable"))
                  if ords == pk || ords `elem` map ixOrdinals (tblIndexes t)
                    then pure t
                    else do
                      let ixName' = fromMaybe (autoName (putTable t snap) name (map (colName . (cols' !!)) ords) "key") (conName c)
                      when (relationTaken (putTable t snap) ixName') $ throwIO (sqlError "42P07" ("relation \"" ++ ixName' ++ "\" already exists"))
                      let keys = [IndexKey o Nothing (types !! o) False False "C" | o <- ords]
                          ix = Index ixName' keys True True Nothing 0 (emptyTree pageSizeDefault indexCodec) [] Nothing Nothing []
                      pure t {tblIndexes = sortOn (encode . ixName) (tblIndexes t ++ [ix]), tblUnique = tblUnique t ++ [ords]}
          )
          tbl0
          tableCons
      -- EXCLUDE constraints become their backing indexes (gist.md §7)
      tbl1x <- foldM (\t c -> do
          ix <- exclusionIndex ctx (putTable t snap) t c
          pure t {tblIndexes = sortOn (encode . ixName) (tblIndexes t ++ [ix])}) tbl1 [c | c <- ctConstraints st, conKind c == "exclude"]
      let tbl1 = tbl1x
      -- CHECK constraints
      -- column CHECKs come first (an auto-derived name is assigned before a later explicit one)
      let colChecks = concat [[c {conColumns = [cdName d]} | c <- cdConstraints d, conKind c == "check"] | d <- defs]
          checkCons = colChecks ++ [c | c <- ctConstraints st, conKind c == "check"]
      checks <- fmap concat . forM checkCons $ \c -> case conExpr c of
        Just (Stored txt e) -> do
          -- structural rejections before any name resolves: a subquery (0A000), a parameter (42P02)
          when (hasSubquery e) $ throwIO (featureNotSupported "cannot use subquery in check constraint")
          forM_ (paramsIn e) $ \i -> throwIO (sqlError "42P02" ("there is no parameter $" ++ show i))
          cframe <- newFrame
          cr <- newResolver [] (tableBindings tbl1 Nothing) cframe Nothing (queryHooks ctx) (Just (qcMeter ctx))
          ce <- resolve cr e (Just tBool)
          when (exType ce /= tBool) $ throwIO (typeMismatch "argument of CHECK must be type boolean")
          touchedCols <- touched cr
          let ref = case IS.toList touchedCols of
                [i] -> Just (colName (cols' !! i))
                _ -> Nothing
          pure [(conName c, ref, txt, e)]
        _ -> pure []
      checkList <-
        foldM
          ( \acc (mname, ref, txt, e) -> do
              n <- case mname of
                Just n -> do
                  when (any ((== n) . chkName) acc) $ throwIO (sqlError "42710" ("constraint \"" ++ n ++ "\" for relation \"" ++ name ++ "\" already exists"))
                  pure n
                Nothing -> pure (head [cand | s <- [0 :: Int ..], let cand = objectName name ref ("check" ++ (if s == 0 then "" else show s)), not (any ((== cand) . chkName) acc), not (checkTaken ((if isTemp then tempDomain else mainDomain) snap) cand)])
              pure (acc ++ [Check n txt e])
          )
          []
          checks
      let tbl2 = tbl1 {tblChecks = sortOn (encode . chkName) checkList}
          fkCons = [c {conColumns = [cdName d]} | d <- defs, c <- cdConstraints d, conKind c == "foreign_key"] ++ [c | c <- ctConstraints st, conKind c == "foreign_key"]
      fks <- foldM (\acc c -> do
                      let taken = map chkName checkList ++ [ixName ix | ix <- tblIndexes tbl2, ixConstraint ix] ++ map fkName acc
                      fk <- resolveForeignKey snap tbl2 {tblForeignKeys = acc} taken (schemaConstraintNames snap) c
                      pure (acc ++ [fk])) [] fkCons
      pure (putTable tbl2 {tblForeignKeys = sortOn (encode . fkName) fks} snap)
  where
    ixOrdinals ix = map ikColumn (ixKeys ix)
    checkTaken s n = any (any ((== n) . chkName) . tblChecks) (M.elems (snTables s))

-- | Every constraint name of the schema's tables (the derived-name walk, constraints.md §4.3).
schemaConstraintNames :: Snapshot -> [Name]
schemaConstraintNames s = concat [map chkName (tblChecks t) ++ [ixName ix | ix <- tblIndexes t, ixConstraint ix] ++ map fkName (tblForeignKeys t) | t <- M.elems (snTables s)]

keyable :: SqlType -> Bool
keyable t = not (isFloat t) || True

columnOrdinal :: [Column] -> Name -> IO Int
columnOrdinal cols n = case lookup n (zip (map colName cols) [0 ..]) of
  Just i -> pure i
  Nothing -> throwIO (undefinedColumn ("column \"" ++ n ++ "\" named in key does not exist"))

-- | PostgreSQL's ChooseRelationName: "<table>_<cols>_<suffix>" with the smallest free number,
-- truncating the longer of table/column parts so the name fits 63 bytes.
autoName :: Snapshot -> Name -> [Name] -> String -> Name
autoName snap table cols suffix = autoNameJoined snap table (foldr1 (\a b -> a ++ "_" ++ b) cols) suffix

autoNameJoined :: Snapshot -> Name -> String -> String -> Name
autoNameJoined snap table column kind = autoNameReserved snap table column kind []

autoNameReserved :: Snapshot -> Name -> String -> String -> [Name] -> Name
autoNameReserved snap table column kind reserved =
  head [n | i <- [0 :: Int ..], let label = kind ++ (if i == 0 then "" else show i), let n = fit label table column, not (relationTaken snap n), n `notElem` reserved, n /= table, not (constraintName && n `elem` schemaNames)]
  where
    -- a UNIQUE / EXCLUDE / PRIMARY KEY name is its constraint's too: it avoids every constraint
    -- name in the schema (constraints.md §6.7, PostgreSQL's ChooseRelationName(isconstraint))
    constraintName = kind `elem` ["key", "excl", "pkey"]
    schemaNames = schemaConstraintNames snap
    blen = B.length . encode
    fit label l r
      | blen l + blen r > 63 - blen label - 2 =
          if blen l > blen r then fit label (init l) r else fit label l (init r)
      | otherwise = l ++ "_" ++ r ++ "_" ++ label

-- | PostgreSQL's makeObjectName (grammar.md §3.1): `<table>[_<col>]_<label>` within 63 bytes, the
-- longer part shortened first, never splitting a character.
objectName :: Name -> Maybe Name -> String -> Name
objectName table col suffix = case col of
  Nothing -> one table
  Just c -> two table c
  where
    blen = B.length . encode
    one l
      | blen l > 63 - blen suffix - 1 = one (init l)
      | otherwise = l ++ "_" ++ suffix
    two l r
      | blen l + blen r > 63 - blen suffix - 2 = if blen l > blen r then two (init l) r else two l (init r)
      | otherwise = l ++ "_" ++ r ++ "_" ++ suffix

-- | A column default: a literal is pre-evaluated and coerced; any other expression is kept.
columnDefault :: Resolver -> Expr -> SqlType -> IO DefaultValue
columnDefault r syntax t = do
  validateDefault syntax
  case literalOf syntax of
    Just lit@(Lit k txt) -> do
      when (k == LString && (isInteger t || tKind t == KDecimal || tKind t == KBool)) $ throwIO (typeMismatch ("column is of type " ++ typeName t ++ " but default expression is of type text"))
      -- a host typmod is applied when the default is, not here (host-types.md §2.5)
      e <- resolveAssignment r lit (stripHostTypmods t)
      m <- maybe (throwIO (sqlError "XX000" "no meter")) pure (rMeter r)
      if k == LString && tKind t == KDate && txt `elem` ["now", "today", "tomorrow", "yesterday"]
        then pure (DefExpr (exprText syntax) (unwrap syntax))
        else DefConst <$> exRun e m
    _ -> do
      _ <- resolveAssignment r syntax t
      pure (DefExpr (exprText syntax) (unwrap syntax))
  where
    exprText (Stored s _) = s
    exprText _ = ""

validateDefault :: Expr -> IO ()
validateDefault e0 = go (unwrap e0)
  where
    go e = do
      case e of
        ColName _ -> throwIO (featureNotSupported "cannot use column reference in DEFAULT expression")
        Param i -> throwIO (sqlError "42P02" ("there is no parameter $" ++ show i))
        Subquery _ -> throwIO (featureNotSupported "cannot use subquery in DEFAULT expression")
        Exists _ -> throwIO (featureNotSupported "cannot use subquery in DEFAULT expression")
        In _ _ (Just _) _ -> throwIO (featureNotSupported "cannot use subquery in DEFAULT expression")
        WindowCall {} -> throwIO (sqlError "42P20" "window functions are not allowed in DEFAULT expressions")
        Call f | fName f `elem` ["count", "sum", "avg", "min", "max"] -> throwIO (sqlError "42803" "aggregate functions are not allowed in DEFAULT expressions")
        _ -> pure ()
      mapM_ go (children e)

dropTables :: Snapshot -> [QName] -> Bool -> Bool -> IO Snapshot
dropTables snap0 names ifExists cascade = do
  let ns = nub (map last names)
  forM_ ns $ \n -> when (n `elem` catalogNames) $ throwIO (sqlError "42809" ("cannot drop system relation \"" ++ n ++ "\""))
  forM_ ns $ \n -> case lookupTable snap0 n of
    Just _ | isMatview snap0 n -> throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not a table"))
    Just _ -> pure ()
    Nothing
      | M.member n (snViews snap0) || M.member n (snSequences snap0) || any (any ((== n) . ixName) . tblIndexes) (M.elems (snTables snap0)) ->
          throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not a table"))
      | ifExists -> pure ()
      | otherwise -> throwIO (undefinedTable ("table \"" ++ n ++ "\" does not exist"))
  let fkDeps = [(tblName t, fkName fk) | t <- M.elems (snTables snap0), tblName t `notElem` ns, fk <- tblForeignKeys t, fkParent fk `elem` ns]
  forM_ ns $ \n -> when (not cascade && any (\t -> tblName t `notElem` ns && any ((== n) . fkParent) (tblForeignKeys t)) (M.elems (snTables snap0))) $
    throwIO (sqlError "2BP01" ("cannot drop table " ++ n ++ " because other objects depend on it"))
  let snap = dropForeignKeys fkDeps snap0
      -- a view reading a dropped table, or a sequence one of them owns, depends on it
      ownedSeqs = [seqName q | q <- M.elems (snSequences snap0), Just (o, _) <- [seqOwner q], o `elem` ns]
      dependents = [viewName v | v <- M.elems (snViews snap), any (\(k, d) -> (k == 0 && d `elem` ns) || (k == 2 && d `elem` ownedSeqs)) (viewDeps v) || any (`viewDefaultUses` v) ownedSeqs]
  snap' <-
    if null dependents
      then pure snap
      else if cascade then dropViewClosure snap dependents True else throwIO (sqlError "2BP01" ("cannot drop table " ++ head ns ++ " because other objects depend on it"))
  let owned = [seqName q | q <- M.elems (snSequences snap'), Just (o, _) <- [seqOwner q], o `elem` ns]
  pure (foldl (flip dropTable) snap' {snSequences = foldr M.delete (snSequences snap') owned} ns)

-- ALTER TABLE (alter.md) ---------------------------------------------------------------------------

-- | Apply every action left to right to a working copy; publish only when all succeed.
alterTable :: QCtx -> Snapshot -> Name -> Bool -> [AlterAction] -> Bool -> IO Snapshot
alterTable ctx snap0 name ifExists actions viewOnly = do
  -- a statement that needs an unparsed stored definition is XX003 (unparsable-definitions.md §3)
  forM_ (lookupTable snap0 name) $ \t -> do
    let firstOf ds = forM_ (take 1 ds) (throwIO . unparsedError)
        texts = unparsedChecks t ++ map snd (unparsedIndexes t) ++ [d | c <- tblColumns t, Just d <- [unparsedDefault c]]
    -- every action re-plans the views that read the table
    firstOf [d | v <- M.elems (snViews snap0), (0, name) `elem` viewDeps v, Just d <- [viewUnparsed snap0 v]]
    forM_ actions $ \a -> case aaAction a of
      act | act `elem` ["rename_table", "rename_column"] -> firstOf texts
      act | act `elem` ["drop_column", "drop_column_cascade"] -> firstOf (unparsedChecks t ++ map snd (unparsedIndexes t))
      "type" -> firstOf (unparsedChecks t ++ map snd (unparsedIndexes t) ++ [d | c <- tblColumns t, Just n <- [aaName a], colName c == n, Just d <- [unparsedDefault c]])
      _ -> pure ()
  snap1 <- alterTable0 ctx snap0 name ifExists actions viewOnly
  -- views.md §8: a new column must not capture (or make ambiguous) a name in a dependent view's
  -- body; each direct dependent re-plans and must bind every name as before
  when (any ((== "add_column") . aaAction) actions && isJust (lookupTable snap0 name)) $ do
    let m = qcMeter ctx
        dependents = [v | v <- M.elems (snViews snap0), (0, name) `elem` viewDeps v]
        planIn s v = do
          inits <- newIORef []
          deps <- newIORef []
          unmetered m (withBindTrace m (() <$ planStatement ctx {qcSnapshot = s, qcCtes = M.empty, qcOuter = Nothing, qcInits = inits, qcDeps = deps} (viewQuery v)))
    forM_ dependents $ \v -> do
      (_, before) <- planIn snap0 v
      after <- (Just . snd <$> planIn snap1 v) `catch` (\(_ :: SqlError) -> pure Nothing)
      when (after /= Just before) $
        throwIO (featureNotSupported ("cannot alter table " ++ name ++ " because it would change the definition of view " ++ viewName v))
  pure snap1

alterTable0 :: QCtx -> Snapshot -> Name -> Bool -> [AlterAction] -> Bool -> IO Snapshot
alterTable0 ctx snap0 name ifExists actions viewOnly
  | isMatview snap0 name = do
      when viewOnly $ throwIO (sqlError "42809" ("\"" ++ name ++ "\" is not a view"))
      unless (all ((`elem` ["rename_table", "rename_column"]) . aaAction) actions) $
        throwIO (sqlError "42809" ("ALTER action cannot be performed on relation \"" ++ name ++ "\""))
      -- both halves: the view entry (and its dependents' text), then the table
      snapV <- alterViewNamed
      let renamed = case actions of
            [a] | aaAction a == "rename_column", Just old <- aaName a, Just nn <- aaNewName a -> case lookupTable snapV name of
              Just t -> putTable t {tblColumns = [if colName c == old then c {colName = nn} else c | c <- tblColumns t]} snapV
              Nothing -> snapV
            _ -> snapV
      pure renamed
  | M.member name (snViews snap0) = alterViewNamed
  | otherwise = case lookupTable snap0 name of
      Nothing
        | relationTaken snap0 name -> throwIO (sqlError "42809" ("\"" ++ name ++ "\" is not a table"))
        | ifExists -> pure snap0
        | otherwise -> throwIO (undefinedTable ("relation \"" ++ name ++ "\" does not exist"))
      Just _ -> do
        when viewOnly $ throwIO (sqlError "42809" ("\"" ++ name ++ "\" is not a view"))
        scanned <- newIORef False
        -- phase 1 (PostgreSQL's ATPrepCmd): every ALTER COLUMN TYPE names an existing column and a
        -- type its indexes can serve, before any action rewrites a row
        forM_ (lookupTable snap0 name) $ \t0 -> do
          forM_ (zip [0 :: Int ..] actions) $ \(k, ac) -> when (aaAction ac == "type") $ do
            let n = fromMaybe "" (aaName ac)
                addedBefore = [cdName d | ac' <- take k actions, aaAction ac' == "add_column", Just d <- [aaColumn ac']]
            when (isNothing (tableColumnIndex t0 n) && n `notElem` addedBefore) $ throwIO (undefinedColumn ("column \"" ++ n ++ "\" of relation \"" ++ name ++ "\" does not exist"))
          forM_ actions $ \ac -> when (aaAction ac == "type") $ do
            let n = fromMaybe "" (aaName ac)
            case tableColumnIndex t0 n of
              Nothing -> pure ()
              Just i -> do
                r0 <- plainResolver ctx
                newT <- resolveType r0 (fromMaybe (plainType "text") (aaType ac))
                forM_ (tblIndexes t0) $ \ix -> when (any ((== i) . ikColumn) (ixKeys ix)) $ case ixKind ix of
                  1 -> ginOpclass newT
                  2 -> gistOpclass newT
                  _ -> pure ()
        -- PostgreSQL's passes: a CASCADE column drop runs before an ALTER COLUMN TYPE, so a view the
        -- drop removes no longer blocks the type change
        let cascadeDrops = [ac | ac <- actions, aaAction ac == "drop_column_cascade"]
            ordered = if any ((== "type") . aaAction) actions && not (null cascadeDrops) then cascadeDrops ++ [ac | ac <- actions, aaAction ac /= "drop_column_cascade"] else actions
        (snap', _) <- foldM (step scanned) (snap0, name) ordered
        pure snap'
  where
    m = qcMeter ctx
    alterViewNamed = case actions of
      [a] | aaAction a == "rename_table", Just nn <- aaNewName a -> do
        when (take 4 nn == "jed_") $ throwIO (sqlError "42939" ("relation name \"" ++ nn ++ "\" is reserved"))
        when (relationTaken snap0 nn) $ throwIO (sqlError "42P07" ("relation \"" ++ nn ++ "\" already exists"))
        let v = (snViews snap0) M.! name
            moved = M.map (\w -> w {viewDeps = [if d == (1, name) then (1, nn) else d | d <- viewDeps w]}) (M.insert nn v {viewName = nn} (M.delete name (snViews snap0)))
        -- a materialized view's table half moves with it (materialized-views.md §9)
        let withHalf sx = case lookupTable snap0 name of
              Just t | isMatview snap0 name -> putTable t {tblName = nn} (dropTable name sx)
              _ -> sx
        snapR <- rewriteDependents (withHalf snap0 {snViews = moved}) (1, nn) (renameRelationIn name nn)
        -- views.md §8: each direct dependent re-plans to the same dependencies (a capture fails)
        forM_ [w | w <- M.elems (snViews snapR), (1, nn) `elem` viewDeps w, viewName w /= nn] $ \w -> do
          depsRef <- newIORef []
          inits <- newIORef []
          ok <- (True <$ unmetered m (planStatement ctx {qcSnapshot = snapR, qcCtes = M.empty, qcOuter = Nothing, qcInits = inits, qcDeps = depsRef} (viewQuery w))) `catch` (\(e :: SqlError) -> if errCode e == "XX003" then throwIO e else pure False)
          ds <- readIORef depsRef
          when (not ok || sortOn id (nub ds) /= sortOn id (nub (viewDeps w))) $
            throwIO (featureNotSupported ("cannot alter view " ++ name ++ " because it would change the definition of view " ++ viewName w))
        pure snapR
      [a] | aaAction a == "rename_column", Just old <- aaName a, Just nn <- aaNewName a -> do
        let v = (snViews snap0) M.! name
        unless (old `elem` map vcName (viewColumns v)) $ throwIO (undefinedColumn ("column \"" ++ old ++ "\" does not exist"))
        when (nn `elem` map vcName (viewColumns v)) $ throwIO (sqlError "42701" ("column \"" ++ nn ++ "\" of relation \"" ++ name ++ "\" already exists"))
        let k = length (takeWhile (/= old) (map vcName (viewColumns v)))
        snapR <- rewriteDependents snap0 (1, name) (freezeColumnsIn name k (map vcName (viewColumns v)))
        pure snapR {snViews = M.insert name v {viewColumns = [if vcName c == old then c {vcName = nn} else c | c <- viewColumns v]} (snViews snapR)}
      _ -> do
        let v = (snViews snap0) M.! name
        v' <- foldM alterViewColumn v actions
        pure snap0 {snViews = M.insert name v' (snViews snap0)}
    alterViewColumn v a = case (aaAction a, aaName a) of
      ("set_default", Just c) -> do
        unless (c `elem` map vcName (viewColumns v)) $ throwIO (undefinedColumn ("column \"" ++ c ++ "\" does not exist"))
        -- validated as a table column default is, against the view column's type (views.md §16)
        -- a constant is stored folded to its SQL literal, an expression as its canonical text
        -- (introspection.md: the canonical column_default)
        folded <- forM (aaExpr a) $ \ex -> do
          inits <- newIORef []
          deps <- newIORef []
          p <- unmetered m (planStatement ctx {qcCtes = M.empty, qcOuter = Nothing, qcInits = inits, qcDeps = deps} (viewQuery v))
          let k = length (takeWhile (/= c) (map vcName (viewColumns v)))
          r <- plainResolver ctx
          -- (folded against the column's type without its typmod: the store applies that)
          if k < length (plTypes p) then Just <$> columnDefault r ex (withoutModifiers (plTypes p !! k)) else pure Nothing
        let txt = case (aaExpr a, join folded) of
              (Just (Stored _ e), _) | isNullLit e -> Nothing
              (_, Just d@(DefConst _)) -> defaultText d
              (Just (Stored t _), _) -> Just t
              _ -> Nothing
        pure v {viewColumns = [if vcName vc == c then vc {vcDefault = txt} else vc | vc <- viewColumns v]}
      ("drop_default", Just c) -> do
        unless (c `elem` map vcName (viewColumns v)) $ throwIO (undefinedColumn ("column \"" ++ c ++ "\" does not exist"))
        pure v {viewColumns = [if vcName vc == c then vc {vcDefault = Nothing} else vc | vc <- viewColumns v]}
      ("set_option", Just n) -> do
        bits <- parseViewOptions [(n, fromMaybe "true" (aaNewName a))]
        if n == "check_option"
          then do
            unless (autoUpdatable snap0 (viewQuery v)) $ throwIO (featureNotSupported "WITH CHECK OPTION is supported only on automatically updatable views")
            pure v {viewCheckOption = if bits .&. 4 /= 0 then 1 else 2}
          else do
            let bit = if n == "security_barrier" then 1 else 2
            pure v {viewFlags = (viewFlags v .&. complement bit) .|. (bits .&. bit)}
      ("reset_option", Just n) -> pure $ case n of
        "check_option" -> v {viewCheckOption = 0}
        "security_barrier" -> v {viewFlags = viewFlags v .&. complement 1}
        "security_invoker" -> v {viewFlags = viewFlags v .&. complement 2}
        _ -> v
      _ -> throwIO (sqlError "42809" ("\"" ++ name ++ "\" is a view"))
    colIdx t c = maybe (throwIO (undefinedColumn ("column \"" ++ c ++ "\" of relation \"" ++ displayName (tblName t) ++ "\" does not exist"))) pure (tableColumnIndex t c)
    viewsOn snap t = [v | v <- M.elems (snViews snap), (0, tblName t) `elem` viewDeps v]
    -- the views that reference column i of t (views.md §6): those whose body, with the column gone
    -- (and its alias-list entries removed), no longer plans to the same output columns
    columnDependents snap t i = do
      let cols = tblColumns t
          t0 = t {tblColumns = take i cols ++ drop (i + 1) cols, tblIndexes = [], tblChecks = [], tblPrimaryKey = [], tblForeignKeys = []}
      scratch <- rewriteDependents (putTable t0 snap) (0, tblName t) (dropColumnEntryIn (tblName t) i)
      fmap concat . forM (viewsOn snap t) $ \v -> do
        let v' = fromMaybe v (M.lookup (viewName v) (snViews scratch))
            n = length (viewColumns v)
            planOn sn q = do
              inits <- newIORef []
              deps <- newIORef []
              unmetered m (Just <$> planStatement ctx {qcSnapshot = sn, qcInits = inits, qcDeps = deps, qcCtes = M.empty, qcOuter = Nothing} q)
                `catch` (\(_ :: SomeException) -> pure Nothing)
        before <- planOn snap (viewQuery v)
        after <- planOn scratch (viewQuery v')
        pure $ case (before, after) of
          (Just b, Just a') | take n (plTypes b) == take n (plTypes a') && length (plTypes a') >= n -> []
          _ -> [viewName v]
    step scanned (snap, tname) a = do
      let rewriteTable = rewriteWith validationScan
          validationScan tv = do
            done <- readIORef scanned
            writeIORef scanned True
            if done then forM (treeEntries (tblRows tv)) (tableRowValues tv) else scanAll tv
      t <- maybe (throwIO (undefinedTable ("relation \"" ++ tname ++ "\" does not exist"))) pure (lookupTable snap tname)
      let put t' = pure (putTable t' snap, tname)
          cols = tblColumns t
      case aaAction a of
        "rename_table" -> do
          let nn = fromMaybe tname (aaNewName a)
          when (take 4 nn == "jed_") $ throwIO (sqlError "42939" ("relation name \"" ++ nn ++ "\" is reserved"))
          when (relationTaken snap nn) $ throwIO (sqlError "42P07" ("relation \"" ++ nn ++ "\" already exists"))
          let fks = M.map (\c -> c {tblForeignKeys = [if fkParent fk == tname then fk {fkParent = nn} else fk | fk <- tblForeignKeys c]}) (snTables (dropTable tname snap))
              seqs = M.map (\q -> case seqOwner q of Just (o, i) | o == tname -> q {seqOwner = Just (nn, i)}; _ -> q) (snSequences snap)
              views = M.map (\v -> v {viewDeps = [if d == (0, tname) then (0, nn) else d | d <- viewDeps v]}) (snViews snap)
          snapR <- rewriteDependents (putTable t {tblName = nn} snap {snTables = fks, snSequences = seqs, snViews = views}) (0, nn) (renameRelationIn tname nn)
          pure (snapR, nn)
        "rename_column" -> do
          let Just old = aaName a
              Just nn = aaNewName a
          i <- colIdx t old
          when (nn `elem` map colName cols) $ throwIO (sqlError "42701" ("column \"" ++ nn ++ "\" of relation \"" ++ tname ++ "\" already exists"))
          let tbl = [(ColName [old], ColName [nn]), (ColName [tname, old], ColName [tname, nn])]
              re e = substitute tbl e
          snapR <- rewriteDependents snap (0, tname) (freezeColumnsIn tname i (map colName cols))
          pure . (\x -> (x, tname)) . flip putTable snapR $ t
            { tblColumns = [(if j == i then c {colName = nn} else c) {colGenerated = fmap (\(tx, e) -> (renameIdentText old nn tx, re e)) (colGenerated c)} | (j, c) <- zip [0 ..] cols]
            , tblChecks = [c {chkExpr = re (chkExpr c)} | c <- tblChecks t]
            , tblIndexes = [ix {ixKeys = [k {ikExpr = fmap (\(tx, e) -> (tx, re e)) (ikExpr k)} | k <- ixKeys ix], ixPredicate = fmap (\(tx, e) -> (if null (ixExclude ix) then tx else renameIdentText old nn tx, re e)) (ixPredicate ix)} | ix <- tblIndexes t]
            }
        "rename_constraint" -> do
          let Just old = aaName a
              Just nn = aaNewName a
              names = map chkName (tblChecks t) ++ [ixName ix | ix <- tblIndexes t, ixConstraint ix] ++ map fkName (tblForeignKeys t)
          unless (old `elem` names) $ throwIO (sqlError "42704" ("constraint \"" ++ old ++ "\" of relation \"" ++ tname ++ "\" does not exist"))
          when (nn `elem` names) $ throwIO (sqlError "42710" ("constraint \"" ++ nn ++ "\" for relation \"" ++ tname ++ "\" already exists"))
          when (old `elem` [ixName ix | ix <- tblIndexes t] && take 4 nn == "jed_") $ throwIO (sqlError "42939" ("relation name \"" ++ nn ++ "\" is reserved"))
          when (old `elem` [ixName ix | ix <- tblIndexes t] && relationTaken snap nn) $ throwIO (sqlError "42P07" ("relation \"" ++ nn ++ "\" already exists"))
          put t
            { tblChecks = [if chkName c == old then c {chkName = nn} else c | c <- tblChecks t]
            , tblIndexes = [if ixName ix == old then ix {ixName = nn} else ix | ix <- tblIndexes t]
            , tblForeignKeys = [if fkName fk == old then fk {fkName = nn} else fk | fk <- tblForeignKeys t]
            }
        "set_default" -> do
          i <- colIdx t (fromMaybe "" (aaName a))
          when (colIdentity (cols !! i) /= 0) $ throwIO (syntaxError ("column \"" ++ colName (cols !! i) ++ "\" is an identity column"))
          when (isJust (colGenerated (cols !! i))) $ throwIO (syntaxError ("column \"" ++ colName (cols !! i) ++ "\" of relation \"" ++ tname ++ "\" is a generated column"))
          r <- plainResolver ctx
          d <- columnDefault r (fromMaybe Default (aaExpr a)) (colType (cols !! i))
          put t {tblColumns = [if j == i then c {colDefault = Just d} else c | (j, c) <- zip [0 ..] cols]}
        "drop_default" -> do
          i <- colIdx t (fromMaybe "" (aaName a))
          when (colIdentity (cols !! i) /= 0) $ throwIO (syntaxError ("column \"" ++ colName (cols !! i) ++ "\" is an identity column"))
          when (isJust (colGenerated (cols !! i))) $ throwIO (syntaxError ("column \"" ++ colName (cols !! i) ++ "\" of relation \"" ++ tname ++ "\" is a generated column"))
          put t {tblColumns = [if j == i then c {colDefault = Nothing} else c | (j, c) <- zip [0 ..] cols]}
        "set_expression" -> do
          i <- colIdx t (fromMaybe "" (aaName a))
          let c = cols !! i
              virtual = colVirtual c
          unless (isJust (colGenerated c)) $ throwIO (sqlError "55000" ("column \"" ++ colName c ++ "\" of relation \"" ++ tname ++ "\" is not a generated column"))
          when (virtual && not (null (tblChecks t))) $
            throwIO (featureNotSupported "ALTER TABLE / SET EXPRESSION is not supported for virtual generated columns in tables with check constraints")
          -- a stored column a foreign key references would need its children re-checked (§12)
          when (not virtual && any (\fk -> fkParent fk == tblName t && i `elem` fkReferenced fk) (concatMap tblForeignKeys (M.elems (snTables snap)))) $
            throwIO (featureNotSupported "ALTER TABLE / SET EXPRESSION on a column a foreign key references is not supported")
          let d = ColumnDef (colName c) (TypeName "" (-1) (-1) 0 0 []) [] Nothing Nothing (Just (Generated (fromMaybe Default (aaExpr a)) (Just (not virtual))))
              plain = [cc {colGenerated = if j == i then Nothing else colGenerated cc, colVirtual = j /= i && colVirtual cc} | (j, cc) <- zip [0 ..] cols]
          nc <- generatedColumn ctx tname [colName cc | cc <- cols, isJust (colGenerated cc)] plain (d, c {colGenerated = Nothing, colVirtual = False})
          let cols' = [if j == i then nc else cc | (j, cc) <- zip [0 ..] cols]
              t1 = t {tblColumns = cols'}
          if virtual
            then do
              when (colNotNull nc) $ do
                rows <- validationScan t
                ve <- virtualEval ctx t1
                forM_ rows $ \vs -> do
                  v <- ve i vs
                  when (isNull v) $ throwIO (sqlError "23502" ("column \"" ++ colName c ++ "\" of relation \"" ++ tname ++ "\" contains null values"))
              put t1
            else do
              gen <- prepareGenerated ctx t1
              writeIORef scanned True
              t' <- rewriteTable t1 cols' (tblPrimaryKey t) (gen Nothing)
              unless (null (tblChecks t')) $ forM_ (treeEntries (tblRows t')) $ \e -> tableRowValues t' e >>= validateRow' (const False) ctx t' {tblColumns = map (\cl -> cl {colNotNull = False}) (tblColumns t')}
              put t'
        "drop_expression" -> do
          i <- colIdx t (fromMaybe "" (aaName a))
          when (colVirtual (cols !! i)) $ throwIO (featureNotSupported "ALTER TABLE / DROP EXPRESSION is not supported for virtual generated columns")
          if isJust (colGenerated (cols !! i))
            then put t {tblColumns = [if j == i then c {colGenerated = Nothing} else c | (j, c) <- zip [0 ..] cols]}
            else if aaIfExists a then pure (snap, tname) else throwIO (sqlError "55000" ("column \"" ++ colName (cols !! i) ++ "\" of relation \"" ++ tname ++ "\" is not a generated column"))
        "drop_not_null" -> do
          i <- colIdx t (fromMaybe "" (aaName a))
          when (i `elem` tblPrimaryKey t) $ throwIO (sqlError "42P16" ("column \"" ++ colName (cols !! i) ++ "\" is in a primary key"))
          when (colIdentity (cols !! i) /= 0) $ throwIO (syntaxError ("column \"" ++ colName (cols !! i) ++ "\" of relation \"" ++ tname ++ "\" is an identity column"))
          put t {tblColumns = [if j == i then c {colNotNull = False} else c | (j, c) <- zip [0 ..] cols]}
        "set_not_null" -> do
          i <- colIdx t (fromMaybe "" (aaName a))
          rows <- scanAll t
          ve <- virtualEval ctx t
          vals <- forM rows $ \vs -> if colVirtual (cols !! i) then ve i vs else pure (vs !! i)
          when (any isNull vals) $ throwIO (sqlError "23502" ("column \"" ++ colName (cols !! i) ++ "\" of relation \"" ++ tname ++ "\" contains null values"))
          put t {tblColumns = [if j == i then c {colNotNull = True} else c | (j, c) <- zip [0 ..] cols]}
        "add_constraint" -> do
          let Just c = aaConstraint a
          virtualConstraintGuard cols c
          case conKind c of
            "check" -> do
              t' <- addCheck snap t c
              rows <- validationScan t'
              let newCheck = [ck | ck <- tblChecks t', chkName ck `notElem` map chkName (tblChecks t)]
              forM_ rows $ \vs -> validateRow' (const False) ctx t' {tblChecks = newCheck} vs
              put t'
            "unique" -> do
              ords <- mapM (colIdx t) (conColumns c)
              let ixn = fromMaybe (autoName snap tname (map (colName . (cols !!)) ords) "key") (conName c)
              when (relationTaken snap ixn) $ throwIO (sqlError "42P07" ("relation \"" ++ ixn ++ "\" already exists"))
              let ix0 = Index ixn [IndexKey o Nothing (colType (cols !! o)) False False "C" | o <- ords] True True Nothing 0 (emptyTree pageSizeDefault indexCodec) [] Nothing Nothing []
              done <- readIORef scanned
              writeIORef scanned True
              ix <- buildIndexWith (not done) ctx t ix0
              put (stageBuiltIndex (qcMeter ctx) ix t {tblIndexes = sortOn (encode . ixName) (tblIndexes t ++ [ix]), tblUnique = tblUnique t ++ [ords]})
            "primary_key" -> do
              unless (null (tblPrimaryKey t)) $ throwIO (sqlError "42P16" ("multiple primary keys for table \"" ++ tname ++ "\" are not allowed"))
              ords <- mapM (colIdx t) (conColumns c)
              let cols' = [if j `elem` ords then col {colNotNull = True} else col | (j, col) <- zip [0 ..] cols]
              t' <- rewriteTable t cols' ords (\vs -> pure vs)
              -- the re-keyed table's indexes are rebuilt over one more scan (as ALTER COLUMN TYPE's)
              unless (null (tblIndexes t')) $ () <$ scanAll t'
              put t'
            "foreign_key" -> do
              let taken = map chkName (tblChecks t) ++ [ixName ix | ix <- tblIndexes t, ixConstraint ix] ++ map fkName (tblForeignKeys t)
                  others = schemaConstraintNames ((if tblTemp t then tempDomain else mainDomain) (dropTable tname snap))
              fk <- resolveForeignKey snap t taken others c
              rows <- validationScan t
              validateForeignKey snap t fk rows
              put t {tblForeignKeys = sortOn (encode . fkName) (tblForeignKeys t ++ [fk])}
            "exclude" -> do
              ix0 <- exclusionIndex ctx snap t c
              done <- readIORef scanned
              writeIORef scanned True
              ix <- buildIndexWith (not done) ctx t ix0
              -- the validating scan: each unordered pair of participating rows charges one
              -- constraint_check (alter.md §2.6)
              fn <- indexKeyFn ctx t ix
              rows <- forM (treeEntries (tblRows t)) $ \e -> (,) e <$> tableRowValues t e
              parts <- fmap concat . forM rows $ \(e, vs) -> do
                es <- if any (\k -> isNull (vs !! ikColumn k)) (ixKeys ix) then pure [] else fn vs (eKey e)
                pure [vs | not (null es)]
              let go [] = pure ()
                  go (x : xs) = do
                    forM_ xs $ \y -> do
                      chargeN m costConstraintCheck
                      guard m
                      hit <- exclusionConflict ctx t {tblIndexes = []} ix {ixTree = ixTree ix0} x [y]
                      when hit $ throwIO (sqlError "23P01" ("could not create exclusion constraint \"" ++ ixName ix ++ "\""))
                    go xs
              go parts
              put (stageBuiltIndex (qcMeter ctx) ix t {tblIndexes = sortOn (encode . ixName) (tblIndexes t ++ [ix])})
            k -> throwIO (featureNotSupported ("ALTER TABLE ADD " ++ k ++ " is not implemented yet"))
        act | act `elem` ["drop_constraint", "drop_constraint_cascade"] -> do
          let Just n = aaName a
          if n `elem` map chkName (tblChecks t)
            then put t {tblChecks = filter ((/= n) . chkName) (tblChecks t)}
            else
              if n `elem` [ixName ix | ix <- tblIndexes t, ixConstraint ix]
                then do
                  let deps = fksOnIndex snap t n
                  when (not (null deps) && act == "drop_constraint") $ throwIO (sqlError "2BP01" ("cannot drop constraint " ++ n ++ " on table " ++ tname ++ " because other objects depend on it"))
                  let snapD = dropForeignKeys deps snap
                      tD = (snTables snapD) M.! tname
                  pure (putTable tD {tblIndexes = filter ((/= n) . ixName) (tblIndexes tD)} snapD, tname)
                else
                  if n `elem` map fkName (tblForeignKeys t)
                    then put t {tblForeignKeys = filter ((/= n) . fkName) (tblForeignKeys t)}
                    else if aaIfExists a then pure (snap, tname) else throwIO (sqlError "42704" ("constraint \"" ++ n ++ "\" of relation \"" ++ tname ++ "\" does not exist"))
        act | act `elem` ["drop_primary_key", "drop_primary_key_cascade"] -> do
          when (null (tblPrimaryKey t)) $ throwIO (sqlError "42704" ("table \"" ++ tname ++ "\" has no primary key"))
          -- a foreign key that resolved to the primary key depends on it: RESTRICT or CASCADE
          let inbound = fksOnPrimaryKey snap t
          when (not (null inbound) && act == "drop_primary_key") $
            throwIO (sqlError "2BP01" ("cannot drop constraint " ++ primaryKeyName tname ++ " on table " ++ tname ++ " because other objects depend on it"))
          let snapF = snap {snTables = M.map (\c -> c {tblForeignKeys = [fk | fk <- tblForeignKeys c, (tblName c, fkName fk) `notElem` inbound]}) (snTables snap)}
              tF = maybe t id (M.lookup tname (snTables snapF))
          t' <- rewriteTable tF cols [] pure
          pure (putTable t' snapF, tname)
        "add_column" -> do
          let Just d = aaColumn a
          when (any ((== "primary_key") . conKind) (cdConstraints d) && not (null (tblPrimaryKey t)) && cdName d `notElem` map colName cols) $
            throwIO (sqlError "42P16" ("multiple primary keys for table \"" ++ tname ++ "\" are not allowed"))
          if cdName d `elem` map colName cols
            then if aaIfExists a then pure (snap, tname) else throwIO (sqlError "42701" ("column \"" ++ cdName d ++ "\" of relation \"" ++ tname ++ "\" already exists"))
            else do
              -- plan the new column through CREATE TABLE's column machinery on a scratch table
              -- defaults resolve against the statement's state so far (an earlier action's drop is seen)
              tmp <- createTable ctx {qcSnapshot = snap} (putTable t snap) (scratchCreate d {cdConstraints = [c | c <- cdConstraints d, conKind c `notElem` ["foreign_key", "check"]], cdGenerated = Nothing})
              let ncPlain = head (tblColumns ((snTables tmp) M.! scratchName))
              -- a generation clause is admitted against the table's existing columns (generated-columns.md §4.1)
              nc0 <- case cdGenerated d of
                Nothing -> pure ncPlain
                Just _ -> do
                  generatedColumn ctx tname ([colName c | c <- cols, isJust (colGenerated c)] ++ [cdName d]) (cols ++ [ncPlain]) (d, ncPlain)
              mapM_ (virtualConstraintGuard (cols ++ [nc0])) [c {conColumns = [cdName d]} | c <- cdConstraints d, conKind c `elem` ["primary_key", "unique", "exclude", "foreign_key"]]
              let scratchSeqs = [q | q <- M.elems (snSequences tmp), Just (o, _) <- [seqOwner q], o == scratchName]
                  -- the owned sequence is named for the real table (<table>_<column>_seq), unless named
                  explicitSeq = cdIdentity d >>= idSequenceName
                  -- a named inline UNIQUE / EXCLUDE reserves its relation name first
                  inlineNames = [n | c <- cdConstraints d, conKind c `elem` ["unique", "exclude"], Just n <- [conName c]]
                  realName q = fromMaybe (autoNameReserved snap tname (cdName d) "seq" (tname : inlineNames)) (explicitSeq <|> (if take 1 (seqName q) == "$" then Nothing else Just (seqName q)))
                  newSeqs = [q {seqName = realName q} | q <- scratchSeqs]
              forM_ scratchSeqs $ \q -> seqDiscard (qcSeq ctx) (seqName q)
              forM_ newSeqs $ \q -> seqInstall (qcSeq ctx) q {seqOwner = Just (tname, length cols)}
              let nc = case (colDefault nc0, newSeqs) of
                    (Just (DefExpr _ _), q : _) -> let (txt, e) = defaultNextval (seqName q) in nc0 {colDefault = Just (DefExpr txt e)}
                    _ -> nc0
                  ci = length cols
                  snapSeq = snap {snSequences = foldr (\q mp -> M.insert (seqName q) q {seqOwner = Just (tname, ci)} mp) (snSequences snap) newSeqs}
              r <- plainResolver ctx
              dflt <- defaultExpr r nc
              genNew <- prepareGenerated ctx t {tblColumns = [c {colGenerated = Nothing} | c <- cols] ++ [nc]}
              when (colNotNull nc && null newSeqs && isNothing (colDefault nc) && isNothing (colGenerated nc) && treeSize (tblRows t) > 0) $
                throwIO (sqlError "23502" ("column \"" ++ colName nc ++ "\" of relation \"" ++ tname ++ "\" contains null values"))
              virtNew <- virtualEval ctx t {tblColumns = cols ++ [nc]}
              dplan <- if colVirtual nc then pure Nothing else hkDomainPlan (queryHooks ctx) (colType nc)
              t' <- rewriteTable t (cols ++ [nc]) (tblPrimaryKey t) (\vs -> do
                v <- if isJust (colGenerated nc) then last <$> genNew Nothing (vs ++ [nullOf (colType nc)]) else exRun dflt m
                forM_ dplan $ \f -> f m v
                -- a virtual slot stays NULL; its NOT NULL evaluates the expression (§4.1)
                vchk <- if colVirtual nc then virtNew (length cols) (vs ++ [v]) else pure v
                when (colNotNull nc && isNull vchk) $ throwIO (sqlError "23502" ("column \"" ++ colName nc ++ "\" of relation \"" ++ tname ++ "\" contains null values"))
                pure (vs ++ [v]))
              -- the rewrite read every row: a later validation in this statement reads the
              -- rewritten rows with no scan of its own (alter.md §2.6)
              writeIORef scanned True
              let consU = [c | c <- cdConstraints d, conKind c `elem` ["unique", "check"]]
              t2 <- foldM (\tb c -> case conKind c of
                  "check" -> do
                    tb' <- addCheck snapSeq tb c {conColumns = [cdName d]}
                    -- the backfilled rows are validated against the new CHECK (23514)
                    let newCheck = [ck | ck <- tblChecks tb', chkName ck `notElem` map chkName (tblChecks tb)]
                    rows <- forM (treeEntries (tblRows tb')) (tableRowValues tb')
                    forM_ rows $ \vs -> validateRow' (const False) ctx tb' {tblChecks = newCheck, tblColumns = map (\cl -> cl {colNotNull = False}) (tblColumns tb')} vs
                    pure tb'
                  _ -> do
                    let ixn = fromMaybe (autoName snapSeq tname [cdName d] "key") (conName c)
                        ix0 = Index ixn [IndexKey ci Nothing (colType nc) False False "C"] True True Nothing 0 (emptyTree pageSizeDefault indexCodec) [] Nothing Nothing []
                    ix <- buildIndex ctx tb ix0
                    pure (stageBuiltIndex (qcMeter ctx) ix tb {tblIndexes = sortOn (encode . ixName) (tblIndexes tb ++ [ix]), tblUnique = tblUnique tb ++ [[ci]]})) t' consU
              t3 <- foldM (\tb c -> do
                  let taken = map chkName (tblChecks tb) ++ [ixName ix | ix <- tblIndexes tb, ixConstraint ix] ++ map fkName (tblForeignKeys tb)
                  fk <- resolveForeignKey snapSeq tb taken (schemaConstraintNames (dropTable tname snapSeq)) c {conColumns = [cdName d]}
                  rows <- forM (treeEntries (tblRows tb)) (tableRowValues tb)
                  validateForeignKey snapSeq tb fk rows
                  pure tb {tblForeignKeys = sortOn (encode . fkName) (tblForeignKeys tb ++ [fk])}) t2 [c | c <- cdConstraints d, conKind c == "foreign_key"]
              -- the owned sequence keeps the counter the backfill advanced; only its owner changes
              forM_ (M.elems (M.difference (snSequences tmp) (snSequences snap))) $ \q -> do
                st <- readIORef (qcSeq ctx)
                let cur = fromMaybe q (M.lookup (seqName q) (ssChanged st))
                seqInstall (qcSeq ctx) cur {seqOwner = Just (tname, ci)}
              -- ADD … PRIMARY KEY re-keys the table on the new column (NOT NULL, unique)
              t4 <-
                if any ((== "primary_key") . conKind) (cdConstraints d)
                  then do
                    let cols4 = [if j == ci then col {colNotNull = True} else col | (j, col) <- zip [0 ..] (tblColumns t3)]
                    rewriteTable t3 cols4 [ci] pure
                  else pure t3
              pure (putTable t4 snapSeq, tname)
        act | act `elem` ["drop_column", "drop_column_cascade"] -> do
          let Just n = aaName a
          case tableColumnIndex t n of
            Nothing -> if aaIfExists a then pure (snap, tname) else throwIO (undefinedColumn ("column \"" ++ n ++ "\" of relation \"" ++ tname ++ "\" does not exist"))
            Just i -> do
              when (i `elem` tblPrimaryKey t) $ throwIO (featureNotSupported "dropping a primary key column is not implemented yet")
              dependents0 <- columnDependents snap t i
              -- a view reading the column's owned sequence depends on the column too (views.md §6.2)
              let ownedSeqs = [seqName q | q <- M.elems (snSequences snap), seqOwner q == Just (tname, i)]
                  seqViews = [viewName v | v <- M.elems (snViews snap), any (\q -> (2, q) `elem` viewDeps v || viewDefaultUses q v) ownedSeqs]
                  dependents = dependents0 ++ [v | v <- seqViews, v `notElem` dependents0]
              -- a column only an exclusion's WHERE reads is a normal dependency (gist.md §7.1)
              let predOnly = [ix | ix <- tblIndexes t, not (null (ixExclude ix)), all ((/= i) . ikColumn) (ixKeys ix), maybe False (\(_, e) -> mentions n e) (ixPredicate ix)]
              when (not (null predOnly) && act == "drop_column") $ throwIO (sqlError "2BP01" ("cannot drop column " ++ n ++ " of table " ++ tname ++ " because other objects depend on it"))
              let usedByView = not (null dependents)
              when (usedByView && act == "drop_column") $ throwIO (sqlError "2BP01" ("cannot drop column " ++ n ++ " of table " ++ tname ++ " because other objects depend on it"))
              let genDeps = [colName c | (j, c) <- zip [0 :: Int ..] cols, j /= i, Just (_, ex) <- [colGenerated c], n `elem` columnNamesIn ex]
              when (not (null genDeps) && act == "drop_column") $ throwIO (sqlError "2BP01" ("cannot drop column " ++ n ++ " of table " ++ tname ++ " because other objects depend on it"))
              if not (null genDeps)
                then do
                  -- CASCADE drops the generated columns that read it first
                  (snapG, _) <- foldM (\acc g -> step scanned acc a {aaName = Just g}) (snap, tname) genDeps
                  step scanned (snapG, tname) a
                else do
                let keepIx ix = not (any (\k -> ikColumn k == i || maybe False (\(_, e) -> mentions n e) (ikExpr k)) (ixKeys ix)) && maybe True (\(_, e) -> not (mentions n e)) (ixPredicate ix)
                    shift k = k {ikColumn = if ikColumn k > i then ikColumn k - 1 else ikColumn k}
                    ixs = [ix {ixKeys = map shift (ixKeys ix)} | ix <- tblIndexes t, keepIx ix]
                    checks = [c | c <- tblChecks t, not (mentions n (chkExpr c))]
                    cols' = take i cols ++ drop (i + 1) cols
                    pk' = [if o > i then o - 1 else o | o <- tblPrimaryKey t]
                    owned = [seqName q | q <- M.elems (snSequences snap), seqOwner q == Just (tname, i)]
                    seqs = M.map (\q -> case seqOwner q of Just (o, j) | o == tname && j > i -> q {seqOwner = Just (o, j - 1)}; _ -> q) (foldr M.delete (snSequences snap) owned)
                -- an FK owned through its local columns goes with the column; one that uses the column
                -- only on its referenced side is an external dependency (alter.md §2.9)
                let sh o = if o > i then o - 1 else o
                    inbound = [(c, fk) | c <- M.elems (snTables snap), fk <- tblForeignKeys c, fkParent fk == tname, i `elem` fkReferenced fk, not (tblName c == tname && i `elem` fkLocal fk)]
                when (not (null inbound) && act == "drop_column") $ throwIO (sqlError "2BP01" ("cannot drop column " ++ n ++ " of table " ++ tname ++ " because other objects depend on it"))
                let dropped = [(tblName c, fkName fk) | (c, fk) <- inbound]
                    ownFks = [ fk {fkLocal = map sh (fkLocal fk), fkReferenced = if fkParent fk == tname then map sh (fkReferenced fk) else fkReferenced fk}
                             | fk <- tblForeignKeys t, i `notElem` fkLocal fk, (tname, fkName fk) `notElem` dropped ]
                    snapF = snap {snTables = M.map (\c -> if tblName c == tname then c else c {tblForeignKeys = [if fkParent fk == tname then fk {fkReferenced = map sh (fkReferenced fk)} else fk | fk <- tblForeignKeys c, (tblName c, fkName fk) `notElem` dropped]}) (snTables snap)}
                t' <- rewriteTable t {tblIndexes = ixs, tblChecks = checks, tblForeignKeys = ownFks, tblStats = M.empty} cols' pk' (\vs -> pure (take i vs ++ drop (i + 1) vs))
                snapV0 <- if null dependents then pure snapF else dropViews snapF dependents False True
                snapV <- rewriteDependents snapV0 (0, tname) (dropColumnEntryIn tname i)
                pure (putTable t' {tblUnique = [[if o > i then o - 1 else o | o <- u] | u <- tblUnique t, i `notElem` u]} snapV {snSequences = seqs}, tname)
        "type" -> do
          let Just n = aaName a
          i <- colIdx t n
          when (isJust (colGenerated (cols !! i)) && isJust (aaExpr a)) $
            throwIO (sqlError "42611" "cannot specify USING when altering type of generated column")
          -- a generated column's expression must assign to the new type (generated-columns.md §6.4)
          forM_ (colGenerated (cols !! i)) $ \(_, gex) -> do
            r0' <- plainResolver ctx
            newT0 <- resolveType r0' (fromMaybe (plainType "text") (aaType a))
            when (colVirtual (cols !! i)) $ virtualTypeCheck n newT0
            gframe <- newFrame
            let plainCols = [cc {colVirtual = False} | cc <- cols]
            gr <- newResolver [] (tableBindings t {tblColumns = plainCols} Nothing) gframe Nothing (queryHooks ctx) (Just m)
            _ <- resolveAssignment gr gex newT0 `catch` \(e :: SqlError) ->
              if errCode e == "42804"
                then throwIO (sqlError "42804" ("generation expression for column \"" ++ n ++ "\" cannot be cast automatically to type " ++ typeName newT0))
                else throwIO e
            pure ()
          when (any (\c -> maybe False (\(_, ex) -> n `elem` columnNamesIn ex) (colGenerated c)) cols) $
            throwIO (featureNotSupported "cannot alter type of a column used by a generated column")
          colViews <- columnDependents snap t i
          unless (null colViews) $ throwIO (featureNotSupported "cannot alter type of a column used by a view or rule")
          r0 <- plainResolver ctx
          newT <- resolveType r0 (fromMaybe (plainType "text") (aaType a))
          -- both sides of a foreign key must stay comparable (constraints.md §6.2 step 5)
          let fkTypeError fk = throwIO (typeMismatch ("foreign key constraint \"" ++ fkName fk ++ "\" cannot be implemented"))
          forM_ (tblForeignKeys t) $ \fk -> forM_ (zip (fkLocal fk) (fkReferenced fk)) $ \(l, rc) -> when (l == i) $ do
            parentT <- if fkParent fk == tname then pure t else maybe (throwIO (undefinedTable ("relation \"" ++ fkParent fk ++ "\" does not exist"))) pure (lookupTable snap (fkParent fk))
            let rt = if fkParent fk == tname && rc == i then newT else colType (tblColumns parentT !! rc)
            unless (comparablePair newT rt) (fkTypeError fk)
          forM_ [(c, fk) | c <- M.elems (snTables snap), fk <- tblForeignKeys c, fkParent fk == tname] $ \(c, fk) ->
            forM_ (zip (fkLocal fk) (fkReferenced fk)) $ \(l, rc) -> when (rc == i && not (tblName c == tname && l == i)) $ do
              let lt = colType (tblColumns c !! l)
              unless (comparablePair lt newT) (fkTypeError fk)
          -- the new type must serve every index and key the column is in
          when (i `elem` tblPrimaryKey t && not (indexable newT)) $ throwIO (featureNotSupported ("primary key of type " ++ typeName newT ++ " is not supported"))
          forM_ (tblIndexes t) $ \ix -> when (any ((== i) . ikColumn) (ixKeys ix)) $ case ixKind ix of
            1 -> ginOpclass newT
            2 -> gistOpclass newT
            _ -> unless (indexable newT) $ throwIO (featureNotSupported ("type " ++ typeName newT ++ " is not indexable"))
          frame <- newFrame
          r <- newResolver (qcArgs ctx) (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just m)
          conv <- case aaExpr a of
            Just e -> do
              x <- resolve r e Nothing
              pure (\vs -> setFrame frame vs >> exRun x m >>= \v -> castValue (Just m) v newT >>= applyTypmods (Just m) False newT)
            Nothing -> do
              unless (castAllowed (colType (cols !! i)) newT) $ throwIO (sqlError "42804" ("column \"" ++ n ++ "\" cannot be cast automatically to type " ++ typeName newT))
              if characterLimit newT
                then do
                  let base = withoutModifiers newT
                      convertBase = withoutModifiers (colType (cols !! i)) /= base
                  pure $ \vs -> do
                    when convertBase (operation m)
                    v <- castValue (Just m) (vs !! i) base
                    operation m
                    assignValue newT v
                else pure (\vs -> castValue (Just m) (vs !! i) newT >>= applyTypmods (Just m) True newT)
          -- a default that does not take the new type as it is becomes `cast ( old as type )` (alter.md §2.4)
          newDefault <- case colDefault (cols !! i) of
            Just (DefExpr txt e) | colIdentity (cols !! i) == 0 -> do
              rd <- plainResolver ctx
              dt <- (Just . exType <$> unmetered m (resolve rd e Nothing)) `catch` \(_ :: SqlError) -> pure Nothing
              let declared = fromMaybe (plainType "text") (aaType a)
                  checked = isNothing (aaExpr a) && characterLimit newT
                  tn = if checked then declared {tnName = "text", tnPrecision = -1, tnMods = []} else declared
              pure $ if dt == Just newT || isNothing dt || (checked && fmap withoutModifiers dt == Just (withoutModifiers newT))
                then colDefault (cols !! i)
                else Just (DefExpr ("cast ( " ++ txt ++ " as " ++ typeNameText tn ++ " )") (Cast e tn))
            other -> pure other
          let cols' = [if j == i then c {colType = newT, colDefault = newDefault} else c | (j, c) <- zip [0 ..] cols]
              ixs = [ix {ixKeys = [if ikColumn k == i then k {ikType = newT} else k | k <- ixKeys ix]} | ix <- tblIndexes t]
          dplan <- hkDomainPlan (queryHooks ctx) newT
          t' <- rewriteTable t {tblIndexes = ixs, tblStats = M.empty} cols' (tblPrimaryKey t) (\vs -> do
            v <- conv vs
            forM_ dplan $ \f -> f m v
            pure (take i vs ++ [v] ++ drop (i + 1) vs))
          -- the end state re-validates every CHECK and rebuilds the indexes over one scan
          forM_ (treeEntries (tblRows t')) $ \e -> tableRowValues t' e >>= \vs -> validateRow' (const False) ctx t' {tblColumns = map (\c -> c {colNotNull = False}) (tblColumns t')} vs
          unless (null (tblIndexes t')) $ () <$ scanAll t'
          -- an identity column's sequence takes the new type (ALTER SEQUENCE … AS), also one this
          -- statement added
          seqs' <-
            if colIdentity (cols !! i) /= 0 && isInteger newT
              then forM [q | q <- M.elems (snSequences snap), seqOwner q == Just (tname, i)] $ \q -> do
                sq <- sequenceDefinition (resolveType r0) (seqName q) (Just q) [SeqOption "as" Nothing (Just (plainType (typeName newT)))]
                seqInstall (qcSeq ctx) sq
                pure sq
              else pure []
          pure (putTable t' snap {snSequences = foldr (\q -> M.insert (seqName q) q) (snSequences snap) seqs'}, tname)
        "add_identity" -> do
          let Just n = aaName a
              Just ident = aaIdentity a
          i <- colIdx t n
          let c = cols !! i
          unless (isInteger (colType c) && isNothing (tDomain (colType c))) $ throwIO (sqlError "22023" "identity column type must be smallint, integer, or bigint")
          r <- plainResolver ctx
          let seqN = fromMaybe (autoNameReserved snap tname n "seq" [tname]) (idSequenceName ident)
          when (relationTaken snap seqN) $ throwIO (sqlError "42P07" ("relation \"" ++ seqN ++ "\" already exists"))
          sq0 <- sequenceDefinition (resolveType r) seqN Nothing (idOptions ident ++ [SeqOption "as" Nothing (Just (plainType (typeName (colType c))))])
          when (not (colNotNull c)) $ throwIO (sqlError "55000" ("column \"" ++ n ++ "\" of relation \"" ++ tname ++ "\" must be declared NOT NULL before identity can be added"))
          when (colIdentity c /= 0) $ throwIO (sqlError "55000" ("column \"" ++ n ++ "\" of relation \"" ++ tname ++ "\" is already an identity column"))
          when (isJust (colDefault c)) $ throwIO (sqlError "55000" ("column \"" ++ n ++ "\" of relation \"" ++ tname ++ "\" already has a default value"))
          let sq = sq0 {seqOwner = Just (tname, i)}
              (txt, ex) = defaultNextval seqN
          seqInstall (qcSeq ctx) sq
          pure (putTable t {tblColumns = [if j == i then col {colDefault = Just (DefExpr txt ex), colIdentity = if idAlways ident then 2 else 1} else col | (j, col) <- zip [0 ..] cols]} snap {snSequences = M.insert seqN sq (snSequences snap)}, tname)
        "drop_identity" -> do
          let Just n = aaName a
          i <- colIdx t n
          let c = cols !! i
          if colIdentity c == 0
            then if aaIfExists a then pure (snap, tname) else throwIO (sqlError "55000" ("column \"" ++ n ++ "\" of relation \"" ++ tname ++ "\" is not an identity column"))
            else do
              let owned = [seqName q | q <- M.elems (snSequences snap), seqOwner q == Just (tname, i)]
              -- a view reading the owned sequence blocks dropping it (views.md §10)
              when (or [(2, q) `elem` viewDeps v || viewDefaultUses q v | q <- owned, v <- M.elems (snViews snap)]) $
                throwIO (sqlError "2BP01" ("cannot drop sequence " ++ head owned ++ " because other objects depend on it"))
              forM_ owned (seqDiscard (qcSeq ctx))
              pure (putTable t {tblColumns = [if j == i then col {colDefault = Nothing, colIdentity = 0} else col | (j, col) <- zip [0 ..] cols]} snap {snSequences = foldr M.delete (snSequences snap) owned}, tname)
        "set_identity" -> do
          let Just n = aaName a
          i <- colIdx t n
          let c = cols !! i
          when (colIdentity c == 0) $ throwIO (sqlError "55000" ("column \"" ++ n ++ "\" of relation \"" ++ tname ++ "\" is not an identity column"))
          let owned = [q | q <- M.elems (snSequences snap), seqOwner q == Just (tname, i)]
          snap1 <- case owned of
            (q : _) | not (null (aaSeqOptions a)) -> do
              r <- plainResolver ctx
              q' <- sequenceDefinition (resolveType r) (seqName q) (Just q) (aaSeqOptions a)
              seqInstall (qcSeq ctx) q'
              pure snap {snSequences = M.insert (seqName q) q' (snSequences snap)}
            _ -> pure snap
          let ident' = maybe (colIdentity c) (\g -> if g then 2 else 1) (aaGenerated a)
          pure (putTable t {tblColumns = [if j == i then col {colIdentity = ident'} else col | (j, col) <- zip [0 ..] cols]} snap1, tname)
        k -> throwIO (featureNotSupported ("ALTER TABLE " ++ k ++ " is not implemented yet"))
    scratchName = "$alter_scratch"
    scratchCreate d = SCreateTable
      { ctName = [scratchName], ctIfNotExists = False, ctTemp = False, ctColumns = [d {cdConstraints = [c | c <- cdConstraints d, conKind c `notElem` ["unique", "check", "primary_key", "foreign_key"]]}]
      , ctConstraints = [], ctOnCommit = Nothing, ctQuery = Nothing }
    mentions n e = any (\x -> case x of ColName ps -> last ps == n; _ -> False) (universe e)
    universe e = e : concatMap universe (children e)
    scanAll t = do
      chargeN m (fromIntegral (scanPageCount (tblRows t)) * costPageRead)
      guard m
      forM (treeEntries (tblRows t)) $ \e -> do
        chargeN m costStorageRowRead
        guard m
        tableRowValues t e
    addCheck snap t c = case conExpr c of
      Just (Stored txt e) -> do
        cframe <- newFrame
        cr <- newResolver [] (tableBindings t Nothing) cframe Nothing (queryHooks ctx) (Just m)
        ce <- resolve cr e (Just tBool)
        when (exType ce /= tBool) $ throwIO (typeMismatch "argument of CHECK must be type boolean")
        -- the derived name takes the single column the expression reads, and walks past every
        -- constraint name in the table's schema (the temp domain or main, constraints.md §6.7)
        touchedCols <- touched cr
        let ref = case conColumns c of
              [one] -> Just one
              _ -> case IS.toList touchedCols of
                [i] -> Just (colName (tblColumns t !! i))
                _ -> Nothing
            schemaSnap = (if tblTemp t then tempDomain else mainDomain) snap
            n = fromMaybe (head [cand | k <- [0 :: Int ..], let cand = objectName (tblName t) ref ("check" ++ (if k == 0 then "" else show k)), cand `notElem` map chkName (tblChecks t), not (any (any ((== cand) . chkName) . tblChecks) (M.elems (snTables schemaSnap)))]) (conName c)
        when (n `elem` map chkName (tblChecks t)) $ throwIO (sqlError "42710" ("constraint \"" ++ n ++ "\" for relation \"" ++ displayName (tblName t) ++ "\" already exists"))
        let _ = snap
        pure t {tblChecks = sortOn (encode . chkName) (tblChecks t ++ [Check n txt e])}
      _ -> pure t
    -- rebuild the table's rows under a new column list and key, then every index
    rewriteWith scan t cols' pk' f = do
      rows <- scan t
      let types = map colType cols'
          t0 = t {tblColumns = cols', tblPrimaryKey = pk', tblRows = emptyTree pageSizeDefault (tableCodec types pk'), tblNextRowId = if null pk' then 0 else tblNextRowId t}
      newRows <- mapM f rows
      ve <- virtualEval ctx t0
      forM_ newRows $ \vs -> forM_ (zip3 [0 ..] cols' vs) $ \(j, c, v0) -> when (colNotNull c) $ do
       v <- if colVirtual c then ve j vs else pure v0
       when (isNull v) $ throwIO (sqlError "23502" ("column \"" ++ colName c ++ "\" of relation \"" ++ displayName (tblName t) ++ "\" contains null values"))
      (tree, nextId) <- foldM (\(tr, rid) vs -> do
          key <- either throwIO pure (storageKey t0 vs rid)
          when (isJust (treeGet tr key)) $ throwIO (sqlError "23505" ("could not create unique index \"" ++ primaryKeyName (tblName t) ++ "\""))
          row <- planRow (Just m) pageSizeDefault key vs Nothing Nothing pk'
          tr' <- either throwIO pure (treePut tr (Entry key row))
          pure (tr', if null pk' then rid + 1 else rid)) (tblRows t0, tblNextRowId t0) (sortRowsByKey t0 newRows)
      -- a rewrite replaces the store whole: its staged versions go with it, and every record of the
      -- new one is staged (memory.md §7.1)
      let t1 = (t0 {tblRows = tree, tblNextRowId = nextId, tblStaged = 0, tblStagedKeys = M.empty})
          t1s = foldl (\x (Entry k row) -> stageRecord (memActive m) "" k (recordStored pk' k row) x) t1 (treeEntries tree)
      -- an index whose stored definition did not parse is kept as it is (adding a column leaves
      -- its entries valid, unparsable-definitions.md §3.4)
      let unparsed = map fst (unparsedIndexes t)
      ixs <- forM (tblIndexes t) $ \ix -> if ixName ix `elem` unparsed then pure ix else buildIndexWith False ctx t1 ix {ixTree = emptyTree pageSizeDefault indexCodec, ixGistTree = Nothing, ixGistImage = Nothing}
      pure (foldl (\x ix -> stageBuiltIndex m ix x) t1s {tblIndexes = ixs} [ix | ix <- ixs, ixName ix `notElem` unparsed])
    -- an added FK's validating scan over the existing rows (alter.md §2.6): a self-reference
    -- searches the scanned rows, charging constraint_check per candidate tuple
    validateForeignKey snap t fk rows = do
      let tname = tblName t
      parent <- if fkParent fk == tname then pure t else tableOf snap [fkParent fk]
      forM_ rows $ \vs -> do
        let tup = childTuple fk vs
        when (matchFullViolated fk tup) $ throwIO (fkInsertViolation tname (fkName fk))
        when (tupleComplete tup) $ do
          hit <-
            if fkParent fk == tname
              then do
                let want = tupleKey parent fk tup
                    go [] = pure False
                    go (r : rs) = do
                      chargeN m costConstraintCheck
                      guard m
                      let cand = map (r !!) (fkReferenced fk)
                      if tupleComplete cand && isJust want && tupleKey parent fk cand == want then pure True else go rs
                go rows
              else pure (parentHas parent fk tup)
          unless hit $ throwIO (fkInsertViolation tname (fkName fk))
    sortRowsByKey t0 rows = if null (tblPrimaryKey t0) then rows else map snd (sortOn fst [(either (const B.empty) id (storageKey t0 vs 0), vs) | vs <- rows])

-- | Build an index over a table's existing rows, in entry-key order (CREATE INDEX's build).
buildIndex :: QCtx -> Table -> Index -> IO Index
buildIndex = buildIndexWith True

-- | The build scan charges CREATE INDEX's page block and row reads when metered (cost.md §3).
buildIndexWith :: Bool -> QCtx -> Table -> Index -> IO Index
buildIndexWith metered ctx t ix0 = do
  let m = qcMeter ctx
  fn <- indexKeyFn ctx t ix0
  when metered $ chargeN m (fromIntegral (scanPageCount (tblRows t)) * costPageRead) >> guard m
  entries <- fmap concat . forM (treeEntries (tblRows t)) $ \e -> do
    when metered $ chargeN m costStorageRowRead >> guard m
    vals <- tableRowValues t e
    fn vals (eKey e)
  let _ = m
  indexBuild ix0 entries

-- RETURNING ---------------------------------------------------------------------------------------

-- | A RETURNING projection, resolved before the mutation and evaluated over every changed row once
-- the statement has succeeded (Java Returning).
data Ret = Ret
  { rtNames :: [String]
  , rtExprs :: [Expression]
  , rtFrame :: Frame
  , rtBaseOld :: Bool
  , rtOldVis :: Bool
  , rtNewVis :: Bool
  , rtNulls :: [Value]
  , rtPending :: IORef [([Value], [Value])]
  , rtResolver :: Resolver
  , rtSide :: Maybe (Frame, Frame) -- ^ a view target's old / new frames (its old./new. columns are virtual)
  , rtInits :: Meter -> IO () -- ^ RETURNING's uncorrelated subqueries, folded after the rows are produced
  }

-- | A DML target's name scope (views.md §15.2): a table's columns, or a view's columns, virtual
-- over the base row.
data TScope = TScope
  { tsTable :: Table
  , tsName :: Name
  , tsColumns :: [Name]
  , tsOpen :: Frame -> Maybe Name -> IO ([Binding], IM.IntMap (IO Expression))
  , tsFilters :: Frame -> IO [Expression]
  , tsView :: Maybe VTarget
  }

tableScope :: Table -> TScope
tableScope t = TScope t (displayName (tblName t)) (map colName (tblColumns t)) (\_ a -> pure (tableBindings t a, IM.empty)) (\_ -> pure []) Nothing

viewTScope :: VTarget -> TScope
viewTScope vt =
  let top = vlView (head (vtLevels vt))
   in TScope (vtTable vt) (viewName top) (map vcName (viewColumns top)) (viewScope vt) (viewFilters vt) (Just vt)

scopedResolver :: QCtx -> TScope -> Frame -> Maybe Name -> IO Resolver
scopedResolver ctx sc frame alias = do
  (bs, virt) <- tsOpen sc frame alias
  r <- newResolver (qcArgs ctx) bs frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  pure r {rVirtual = virt}

-- | The check-option checks of a write through a view, over their own frame (views.md §15.6).
newChecks :: QCtx -> TScope -> IO ([Value] -> IO ())
newChecks ctx sc = case tsView sc of
  Nothing -> pure (\_ -> pure ())
  Just vt -> do
    frame <- newFrame
    cs <- viewChecks vt frame
    pure (runViewChecks (qcMeter ctx) frame cs)

-- | A data-modifying statement analyzed for its RETURNING shape alone (qcShapeOnly): raised once
-- the RETURNING list resolves, before the statement reads or writes a row (a plain EXPLAIN's or
-- CREATE TABLE AS … WITH NO DATA's data-modifying WITH part, create-table-as.md §3).
data ReturningShape = ReturningShape [String] [SqlType]

instance Show ReturningShape where
  show _ = "ReturningShape"

instance Exception ReturningShape

-- | Run an analysis-only statement for its RETURNING shape: no rows, the snapshot unchanged.
returningShape :: IO (ExecResult, Snapshot) -> Snapshot -> IO (ExecResult, Snapshot)
returningShape act w = (act >> throwIO (sqlError "XX000" "internal: a data-modifying statement analyzed past its RETURNING")) `catch` \(ReturningShape ns ts) -> pure (ExecResult ns ts [], w)

newReturning :: QCtx -> TScope -> Maybe Name -> Maybe Returning -> Bool -> IO (Maybe Ret)
newReturning ctx0 _ _ Nothing _ = if qcShapeOnly ctx0 then throwIO (ReturningShape [] []) else pure Nothing
newReturning ctx0 sc alias (Just ret) baseOld = do
  -- RETURNING's initplans run when it first projects, after the statement's own rows
  retInits <- newIORef []
  let ctx = ctx0 {qcInits = retInits}
  let t = tsTable sc
      target = fromMaybe (tsName sc) alias
      oldA = retOld ret
      newA = retNew ret
      oldRenamed = oldA /= "old"
      newRenamed = newA /= "new"
  when ((oldRenamed && oldA == target) || (newRenamed && newA == target) || (oldRenamed && newRenamed && oldA == newA)) $
    throwIO (sqlError "42712" "table name specified more than once")
  let oldVis = target /= oldA && not (newRenamed && newA == oldA)
      newVis = target /= newA && not (oldRenamed && oldA == newA)
      -- old / new are NULL-extendable (generated-columns.md §5.3)
      colBindings q = [b {bQualifiedOnly = True, bStats = Nothing, bWholeNullable = True} | b <- tableBindings t (Just q)]
  frame <- newFrame
  side <- case tsView sc of
    Nothing -> pure Nothing
    Just _ -> Just <$> ((,) <$> newFrame <*> newFrame)
  (bs0, virt0) <- tsOpen sc frame alias
  let sideScope vis q pick = if not vis then pure ([], IM.empty) else case side of
        Nothing -> pure (colBindings q, IM.empty)
        Just fs -> do
          (b, v) <- tsOpen sc (pick fs) (Just q)
          pure ([x {bQualifiedOnly = True} | x <- b], v)
  (oldBs, oldVirt) <- sideScope oldVis oldA fst
  (newBs, newVirt) <- sideScope newVis newA snd
  let n0 = length bs0
      n1 = n0 + length oldBs
      bs = bs0 ++ oldBs ++ newBs
  r0 <- newResolver (qcArgs ctx) bs frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  let r = r0 {rVirtual = IM.unions [virt0, IM.mapKeys (+ n0) oldVirt, IM.mapKeys (+ n1) newVirt]}
  parts <- fmap concat . forM (retItems ret) $ \it -> case itemExpr it of
    Star q -> do
      let qual = if null q then target else last q
      unless (qual == target || (oldVis && qual == oldA) || (newVis && qual == newA)) $ throwIO (undefinedTable ("missing FROM-clause entry for table \"" ++ qual ++ "\""))
      forM (tsColumns sc) $ \c -> (,) c <$> resolve r (ColName [qual, c]) Nothing
    e -> do
      x <- resolveFolded r e Nothing
      pure [(fromMaybe (outputName e) (itemAlias it), x)]
  when (qcShapeOnly ctx0) $ throwIO (ReturningShape (map fst parts) (map (exType . snd) parts))
  pending <- newIORef []
  pure (Just (Ret (map fst parts) (map snd parts) frame baseOld oldVis newVis (map (nullOf . colType) (tblColumns t)) pending r side (runInits ctx)))

retAdd :: Meter -> Maybe Ret -> Maybe [Value] -> Maybe [Value] -> IO ()
retAdd m Nothing _ _ = modifyIORef' (mAffected m) (+ 1)
retAdd m (Just rt) old new = do
  modifyIORef' (mAffected m) (+ 1)
  modifyIORef' (rtPending rt) ((fromMaybe (rtNulls rt) old, fromMaybe (rtNulls rt) new) :)

retFinish :: Meter -> Maybe Ret -> IO ExecResult
retFinish _ Nothing = pure (ExecResult [] [] [])
retFinish m (Just rt) = do
  pending <- reverse <$> readIORef (rtPending rt)
  unless (null pending) $ rtInits rt m
  rows <- forM pending $ \(old, new) -> do
    case rtSide rt of
      Nothing -> setFrame (rtFrame rt) ((if rtBaseOld rt then old else new) ++ (if rtOldVis rt then old else []) ++ (if rtNewVis rt then new else []))
      Just (fo, fn) -> do
        setFrame (rtFrame rt) (if rtBaseOld rt then old else new)
        setFrame fo old
        setFrame fn new
    charge m costRowProduced
    guard m
    vs <- mapM (\e -> exRun e m) (rtExprs rt)
    -- each RETURNING row is a buffered result row (memory.md §5.1)
    when (memActive m) $ admitBytes m "returning row" (rowBytes vs)
    pure vs
  pure (ExecResult (rtNames rt) (map exType (rtExprs rt)) rows)

-- Sequences ---------------------------------------------------------------------------------------

createSequence :: QCtx -> Snapshot -> Name -> Bool -> [SeqOption] -> IO Snapshot
createSequence ctx snap name ine opts = do
  when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("sequence name \"" ++ name ++ "\" is reserved"))
  if relationTaken snap name
    then if ine then pure snap else throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
    else do
      r <- plainResolver ctx
      sq <- sequenceDefinition (resolveType r) name Nothing opts
      seqInstall (qcSeq ctx) sq
      pure snap {snSequences = M.insert name sq (snSequences snap)}

plainResolver :: QCtx -> IO Resolver
plainResolver ctx = do
  frame <- newFrame
  newResolver (qcArgs ctx) [] frame Nothing (queryHooks ctx) (Just (qcMeter ctx))

alterSequence :: QCtx -> Snapshot -> Name -> Bool -> Maybe Name -> [SeqOption] -> IO Snapshot
alterSequence ctx snap name ifExists newName opts = do
  st <- readIORef (qcSeq ctx)
  case seqLookup snap st name of
    Nothing -> if ifExists then pure snap else throwIO (undefinedTable ("relation \"" ++ name ++ "\" does not exist"))
    Just prev -> case newName of
      Just nn -> do
        when (take 4 nn == "jed_") $ throwIO (sqlError "42939" ("sequence name \"" ++ nn ++ "\" is reserved"))
        when (relationTaken snap nn) $ throwIO (sqlError "42P07" ("relation \"" ++ nn ++ "\" already exists"))
        let renamed = prev {seqName = nn}
            -- a default names its sequence by text: the reference follows the rename (PostgreSQL
            -- stores it by OID), in table and view column defaults alike
            fixCol c = case colDefault c of
              Just (DefExpr txt e) | sequenceReferenced name e ->
                let (t', e') = defaultNextval nn
                 in if txt == fst (defaultNextval name)
                      then c {colDefault = Just (DefExpr t' e')}
                      else
                        let txt' = renameSeqText name nn txt
                         in c {colDefault = Just (DefExpr txt' (either (const e) id (parseExpression txt')))}
              _ -> c
            tables = M.map (\t -> t {tblColumns = map fixCol (tblColumns t)}) (snTables snap)
            -- a view body reading the sequence keeps reading it under its new name
            renameIn v =
              let def' = renameSeqText name nn (viewDefinition v)
                  reads' = (2, name) `elem` viewDeps v
               in v { viewColumns = [vc {vcDefault = fmap (renameSeqText name nn) (vcDefault vc)} | vc <- viewColumns v]
                    , viewDefinition = if reads' then def' else viewDefinition v
                    , viewQuery = if reads' then either (const (viewQuery v)) id (parseStatement def') else viewQuery v
                    , viewDeps = [if d == (2, name) then (2, nn) else d | d <- viewDeps v]
                    }
            views = M.map renameIn (snViews snap)
        seqDiscard (qcSeq ctx) name
        seqInstall (qcSeq ctx) renamed
        modifyIORef' (qcSeq ctx) $ \x -> x {ssHistory = maybe (ssHistory x) (\v -> M.insert nn v (M.delete name (ssHistory x))) (M.lookup name (ssHistory x)), ssLast = if ssLast x == Just name then Just nn else ssLast x}
        pure snap {snTables = tables, snViews = views, snSequences = M.insert nn renamed (M.delete name (snSequences snap))}
      Nothing -> do
        r <- plainResolver ctx
        sq <- sequenceDefinition (resolveType r) name (Just prev) opts
        seqInstall (qcSeq ctx) sq
        pure snap {snSequences = M.insert name sq (snSequences snap)}

-- | Whether an expression holds a subquery anywhere (syntactically).
hasSubquery :: Expr -> Bool
hasSubquery e = case e of
  Subquery _ -> True
  Exists _ -> True
  In _ _ (Just _) _ -> True
  Quantified _ _ _ _ (Just _) -> True
  ArrayCtor _ (Just _) -> True
  _ -> any hasSubquery (children e)

-- | The bind parameters an expression names, in order.
paramsIn :: Expr -> [Int]
paramsIn e = case e of
  Param i -> [i]
  _ -> concatMap paramsIn (children e)

-- | Rewrite a stored default's sequence references: a `'old'` literal that is the first argument of
-- nextval / currval / setval (whatever the spacing) becomes `'new'`.
renameSeqText :: Name -> Name -> String -> String
renameSeqText old new = go []
  where
    lit = "'" ++ old ++ "'"
    go acc [] = reverse acc
    go acc str@(c : rest)
      | take (length lit) str == lit && seqCallBefore acc = go (reverse ("'" ++ new ++ "'") ++ acc) (drop (length lit) str)
      | otherwise = go (c : acc) rest
    -- the reversed text before the literal ends in `<fn> (` (spaces allowed)
    seqCallBefore acc =
      let a1 = dropWhile (== ' ') acc
       in case a1 of
            ('(' : a2) ->
              let w = reverse (takeWhile isIdentChar (dropWhile (== ' ') a2))
               in map toLowerA w `elem` ["nextval", "currval", "setval"]
            _ -> False
    isIdentChar ch = (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
    toLowerA ch = if ch >= 'A' && ch <= 'Z' then toEnum (fromEnum ch + 32) else ch

sequenceReferenced :: Name -> Expr -> Bool
sequenceReferenced n e = case unwrap e of
  Call f | fName f `elem` ["nextval", "currval", "setval"], (Lit LString txt : _) <- fArgs f, Just n' <- pureSeqName txt -> n' == n || any (sequenceReferenced n) (fArgs f)
  x -> any (sequenceReferenced n) (children x)
  where
    pureSeqName t = let t' = filter (/= ' ') t in Just (if take 1 t' == "\"" then filter (/= '"') t' else map toLowerA t')
    toLowerA c = if c >= 'A' && c <= 'Z' then toEnum (fromEnum c + 32) else c

dropSequences :: Snapshot -> [Name] -> Bool -> Bool -> IO Snapshot
dropSequences snap0 names ifExists cascade = do
  -- every name resolves first (42P01), then an identity column's sequence is refused under any
  -- option, before any other dependency (sequences.md §13)
  forM_ names $ \n -> unless (M.member n (snSequences snap0) || ifExists) $ throwIO (undefinedTable ("sequence \"" ++ n ++ "\" does not exist"))
  forM_ names $ \n -> forM_ (M.lookup n (snSequences snap0) >>= seqOwner) $ \(o, i) ->
    forM_ (M.lookup o (snTables snap0)) $ \t -> when (i < length (tblColumns t) && colIdentity (tblColumns t !! i) /= 0) $
      throwIO (sqlError "2BP01" ("cannot drop sequence " ++ n ++ " because column " ++ colName (tblColumns t !! i) ++ " of table " ++ o ++ " requires it"))
  foldM one snap0 names
  where
    one snap n = case M.lookup n (snSequences snap) of
      Nothing -> if ifExists then pure snap else throwIO (undefinedTable ("sequence \"" ++ n ++ "\" does not exist"))
      Just sq -> do
        let referenced = or [sequenceReferenced n e | t <- M.elems (snTables snap), c <- tblColumns t, Just (DefExpr _ e) <- [colDefault c]]
        when (isJust (seqOwner sq) || referenced) $ throwIO (sqlError (if cascade then "0A000" else "2BP01") ("cannot drop sequence " ++ n ++ " because other objects depend on it"))
        let users = [viewName v | v <- M.elems (snViews snap), (2, n) `elem` viewDeps v || viewDefaultUses n v]
        snap' <- if null users then pure snap else if cascade then dropViews snap users False True else throwIO (sqlError "2BP01" ("cannot drop sequence " ++ n ++ " because other objects depend on it"))
        pure snap' {snSequences = M.delete n (snSequences snap')}

-- | Whether a view column default names the sequence (its nextval text).
viewDefaultUses :: Name -> View -> Bool
viewDefaultUses n v = or [maybe False (\d -> either (const False) (sequenceReferenced n) (parseExpression d)) (vcDefault c) | c <- viewColumns v]

-- Views and composite types ------------------------------------------------------------------------

createView :: QCtx -> Snapshot -> Statement -> IO Snapshot
createView ctx snap st = do
  snap1 <- createView0 ctx snap st
  -- views.md §8: a replacement must not change how a direct dependent binds its names
  let name = last (cvName st)
  when (cvReplace st && M.member name (snViews snap)) $ do
    let m = qcMeter ctx
        dependents = [v | v <- M.elems (snViews snap), (1, name) `elem` viewDeps v, viewName v /= name]
        planIn s v = do
          inits <- newIORef []
          deps <- newIORef []
          unmetered m (withBindTrace m (() <$ planStatement ctx {qcSnapshot = s, qcCtes = M.empty, qcOuter = Nothing, qcInits = inits, qcDeps = deps} (viewQuery v)))
    forM_ (sortOn viewName dependents) $ \v -> do
      (_, before) <- planIn snap v
      after <- (Just . snd <$> planIn snap1 v) `catch` (\(_ :: SqlError) -> pure Nothing)
      when (after /= Just before) $
        throwIO (featureNotSupported ("cannot replace view " ++ name ++ " because it would change the definition of view " ++ viewName v))
  pure snap1

createView0 :: QCtx -> Snapshot -> Statement -> IO Snapshot
createView0 ctx snap st = do
  let name = last (cvName st)
  when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("view name \"" ++ name ++ "\" is reserved"))
  let taken = relationTaken snap name
  if taken && cvIfNotExists st
    then pure snap
    else do
      -- TEMP with a non-temp qualifier is a syntax error (the CREATE TEMP TABLE precedent)
      case cvName st of
        [q, _] | cvTemp st && q /= "temp" -> throwIO (syntaxError ("cannot create temporary relation in non-temporary schema \"" ++ q ++ "\""))
        _ -> pure ()
      when (writes (cvQuery st)) $ throwIO (featureNotSupported "views must not contain data-modifying statements in WITH")
      writeIORef (qcDeps ctx) []
      starLog <- newIORef []
      p <- planStatement ctx {qcStars = Just starLog} (cvQuery st)
      deps <- nub . reverse <$> readIORef (qcDeps ctx)
      -- a CHECK OPTION over a view that is not automatically updatable is 0A000 first; then
      -- duplicate output columns are 42701, before any `*` freezing
      flags0 <- parseViewOptions (cvOptions st)
      when ((cvCheckOption st /= 0 || flags0 .&. 12 /= 0) && not (autoUpdatable snap (cvQuery st))) $ throwIO (featureNotSupported "WITH CHECK OPTION is supported only on automatically updatable views")
      let names0 = [if i < length (cvColumns st) then cvColumns st !! i else plNames p !! i | i <- [0 .. length (plTypes p) - 1]]
      when (length (cvColumns st) <= length (plTypes p)) $
        forM_ (zip [0 :: Int ..] names0) $ \(i, n) -> when (n `elem` take i names0) $ throwIO (sqlError "42701" ("column \"" ++ n ++ "\" specified more than once"))
      -- freeze `*` in the stored text, then verify the expanded body plans to the same columns (§5)
      expansions <- readIORef starLog
      (definition, query) <- case freezeStars (cvDefinition st) expansions of
        Nothing -> pure (cvDefinition st, cvQuery st)
        Just txt -> do
          q <- either throwIO pure (parseStatement txt)
          p2 <- (Just <$> planStatement ctx q) `catch` (\(_ :: SqlError) -> pure Nothing)
          case p2 of
            Just p2' | plNames p2' == plNames p && plTypes p2' == plTypes p -> pure (txt, q)
            _ -> throwIO (featureNotSupported "cannot freeze the view's * expansion: an expanded column is ambiguous")
      flags <- parseViewOptions (cvOptions st)
      when (cvCheckOption st /= 0 && (flags .&. 12) /= 0) $ throwIO (sqlError "22023" "check option specified more than once")
      let checkOption
            | cvCheckOption st /= 0 = cvCheckOption st
            | flags .&. 4 /= 0 = 1
            | flags .&. 8 /= 0 = 2
            | otherwise = 0
          types = plTypes p
      when (checkOption /= 0 && not (autoUpdatable snap (cvQuery st))) $ throwIO (featureNotSupported "WITH CHECK OPTION is supported only on automatically updatable views")
      when (length (cvColumns st) > length types) $ throwIO (syntaxError "CREATE VIEW specifies more column names than columns")
      let names = [if i < length (cvColumns st) then cvColumns st !! i else plNames p !! i | i <- [0 .. length types - 1]]
      forM_ (zip [0 :: Int ..] names) $ \(i, n) -> when (n `elem` take i names) $ throwIO (sqlError "42701" ("column \"" ++ n ++ "\" specified more than once"))
      forM_ types $ \t -> when (tKind t == KRecord || (tKind t == KArray && fmap tKind (tElement t) == Just KRecord)) $ throwIO (sqlError "42P16" "column has pseudo-type record")
      when (null names) $ throwIO (featureNotSupported "views must have at least one column")
      cols <-
        if taken
          then do
            unless (cvReplace st) $ throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
            prev <- maybe (throwIO (sqlError "42809" ("\"" ++ name ++ "\" is not a view"))) pure (M.lookup name (snViews snap))
            when (viewMaterialized prev) $ throwIO (sqlError "42809" ("\"" ++ name ++ "\" is not a view"))
            -- a persistent view is not replaced by a temporary one (nor the reverse): the name is taken
            let wantTemp = cvTemp st || take 1 (cvName st) == ["temp"] && length (cvName st) > 1
            when (wantTemp && viewFlags prev .&. 4 == 0) $ throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
            when (length names < length (viewColumns prev)) $ throwIO (sqlError "42P16" "cannot drop columns from view")
            forM_ (zip names (viewColumns prev)) $ \(n, vc) -> when (n /= vcName vc) $ throwIO (sqlError "42P16" ("cannot change name of view column \"" ++ vcName vc ++ "\" to \"" ++ n ++ "\""))
            -- an existing column keeps its type (and typmod)
            prevPlan <- (Just <$> unmetered (qcMeter ctx) (planStatement ctx {qcSnapshot = snap, qcCtes = M.empty, qcOuter = Nothing} (viewQuery prev))) `catch` \(_ :: SqlError) -> pure Nothing
            forM_ prevPlan $ \pp -> forM_ (zip3 (plTypes pp) types (map vcName (viewColumns prev))) $ \(old, new, n) ->
              when (old /= new) $ throwIO (sqlError "42P16" ("cannot change data type of view column \"" ++ n ++ "\" from " ++ typeName old ++ " to " ++ typeName new))
            -- and its collation
            forM_ prevPlan $ \pp -> forM_ (zip3 (plColls pp) (plColls p) (map vcName (viewColumns prev))) $ \(old, new, n) -> do
              let nameOf c = fromMaybe "C" (Jed.Expr.cName (collAsColumn c))
              when (nameOf old /= nameOf new) $ throwIO (sqlError "42P16" ("cannot change collation of view column \"" ++ n ++ "\" from \"" ++ nameOf old ++ "\" to \"" ++ nameOf new ++ "\""))
            pure (zipWith (\n i -> ViewColumn n (if i < length (viewColumns prev) then vcDefault (viewColumns prev !! i) else Nothing)) names [0 ..])
          else pure [ViewColumn n Nothing | n <- names]
      -- a TEMP view, a temp.-qualified one, or one over temp relations is temporary (bit 4)
      let tempDep = or [case d of
                          (0, n) -> maybe False tblTemp (M.lookup n (snTables snap))
                          (1, n) -> maybe False (\w -> viewFlags w .&. 4 /= 0) (M.lookup n (snViews snap))
                          _ -> False
                       | d <- deps]
          -- a replacement of a temporary view stays temporary
          replacedTemp = taken && maybe False (\w -> viewFlags w .&. 4 /= 0) (M.lookup name (snViews snap))
          isTempView = cvTemp st || take 1 (cvName st) == ["temp"] && length (cvName st) > 1 || tempDep || replacedTemp
          v = View name cols definition query deps checkOption ((flags .&. 3) .|. (if isTempView then 4 else 0)) False False
          snap' = snap {snViews = M.insert name v (snViews snap)}
      when (viewCycle snap' name name []) $ throwIO (sqlError "42P17" ("infinite recursion detected in rules for relation \"" ++ name ++ "\""))
      pure snap'

-- | Whether the view dependency graph reaches start again from cur: a search with one visited
-- set for the whole walk, so each view is expanded once (a path-local set is exponential).
viewCycle :: Snapshot -> Name -> Name -> [Name] -> Bool
viewCycle snap start cur _ = go S.empty [cur]
  where
    go _ [] = False
    go seen (n : rest)
      | n `S.member` seen = go seen rest
      | otherwise = case M.lookup n (snViews snap) of
          Nothing -> go (S.insert n seen) rest
          Just v ->
            let ds = [d | (1, d) <- viewDeps v]
             in start `elem` ds || go (S.insert n seen) (ds ++ rest)

parseViewOptions :: [(Name, String)] -> IO Int
parseViewOptions opts = foldM step 0 (zip [0 :: Int ..] opts)
  where
    step flags (i, (n, raw)) = do
      when (n `elem` map fst (take i opts)) $ throwIO (sqlError "22023" ("parameter \"" ++ n ++ "\" specified more than once"))
      let v = map toLowerC raw
      if n == "check_option"
        then case v of
          "local" -> pure (flags .|. 4)
          "cascaded" -> pure (flags .|. 8)
          _ -> throwIO (sqlError "22023" "invalid value for enum option \"check_option\"")
        else do
          bit <- case n of
            "security_barrier" -> pure 1
            "security_invoker" -> pure 2
            _ -> throwIO (sqlError "22023" ("unrecognized parameter \"" ++ n ++ "\""))
          let yes = v == "1" || v == "on" || (not (null v) && (v `isPrefixOf` "true" || v `isPrefixOf` "yes"))
              no = v == "0" || (not (null v) && (v `isPrefixOf` "false" || v `isPrefixOf` "no")) || (length v >= 2 && v `isPrefixOf` "off")
          unless (yes || no) $ throwIO (sqlError "22023" ("invalid value for boolean option \"" ++ n ++ "\""))
          pure (if yes then flags .|. bit else flags)
    toLowerC c = if c >= 'A' && c <= 'Z' then toEnum (fromEnum c + 32) else c

dropViews :: Snapshot -> [Name] -> Bool -> Bool -> IO Snapshot
dropViews snap names ifExists cascade = do
  forM_ names $ \n -> when (n `elem` catalogNames) $ throwIO (sqlError "42809" ("cannot drop system relation \"" ++ n ++ "\""))
  drops0 <- fmap concat . forM names $ \n -> do
    when (M.member n (snTables snap)) $ throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not a view"))
    if M.member n (snViews snap)
      then pure [n]
      else if ifExists then pure [] else throwIO (undefinedTable ("view \"" ++ n ++ "\" does not exist"))
  dropViewClosure snap (nub drops0) cascade

-- | Drop views (and materialized views, both halves) with their dependents under CASCADE.
dropViewClosure :: Snapshot -> [Name] -> Bool -> IO Snapshot
dropViewClosure snap drops0 cascade = do
  let close ds =
        let more = [viewName v | v <- M.elems (snViews snap), viewName v `notElem` ds, any (\(k, d) -> k == 1 && d `elem` ds) (viewDeps v)]
         in if null more then pure ds else if cascade then close (ds ++ more) else throwIO (sqlError "2BP01" ("cannot drop view " ++ head ds ++ " because other objects depend on it"))
  drops <- close drops0
  let halves = [d | d <- drops, isMatview snap d]
  pure (foldl (flip dropTable) snap {snViews = foldr M.delete (snViews snap) drops} halves)

createType :: QCtx -> Snapshot -> Name -> [ColumnDef] -> IO Snapshot
createType ctx snap name defs = do
  when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("type name \"" ++ name ++ "\" is reserved"))
  let builtin = either (const False) (const True) (namedType name)
  when (M.member name (snTypes snap) || builtin) $ throwIO (sqlError "42710" ("type \"" ++ name ++ "\" already exists"))
  frame <- newFrame
  r <- newResolver [] [] frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  fields <-
    foldM
      ( \acc d -> do
          when (cdName d `elem` map fieldName acc) $ throwIO (sqlError "42701" ("attribute \"" ++ cdName d ++ "\" specified more than once"))
          notNull <- foldM (\nn c -> case conKind c of
                                "not_null" -> pure True
                                "null" -> pure nn
                                _ -> throwIO (featureNotSupported "composite type attributes cannot have constraints")) False (cdConstraints d)
          t <- resolveType r (cdType d)
          pure (acc ++ [TField (cdName d) t notNull])
      )
      []
      defs
  let t = tComposite name fields
  when (compositeDepth t > 32) $ throwIO (sqlError "54001" "composite type nesting exceeds 32 levels")
  pure snap {snTypes = M.insert name t (snTypes snap)}

-- Enum types (enum.md) ----------------------------------------------------------------------------

createEnum :: Snapshot -> Name -> [String] -> IO Snapshot
createEnum snap name labels = do
  when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("type name \"" ++ name ++ "\" is reserved"))
  let builtin = either (const False) (const True) (namedType name)
  when (M.member name (snTypes snap) || builtin) $ throwIO (sqlError "42710" ("type \"" ++ name ++ "\" already exists"))
  forM_ (zip [0 :: Int ..] labels) $ \(i, l) -> do
    checkEnumLabel l
    when (l `elem` take i labels) $ throwIO (sqlError "42710" ("enum label \"" ++ l ++ "\" already exists"))
  let keys = take (length labels) (iterate enumAfter [0x80])
  pure snap {snTypes = M.insert name (tEnum name [(l, keyString k) | (l, k) <- zip labels keys]) (snTypes snap)}

checkEnumLabel :: String -> IO ()
checkEnumLabel l = when (utf8Length l > 63) $ throwIO (sqlError "42602" ("invalid enum label \"" ++ l ++ "\""))

keyString :: [Int] -> String
keyString = map toEnum

keyBytes :: String -> [Int]
keyBytes = map fromEnum

-- | The sort-key algorithm of enum.md §3 (a compatibility pin).
enumAfter :: [Int] -> [Int]
enumAfter k = case k of
  (b : rest)
    | b < 0xFF -> [b + 1]
    | otherwise -> 0xFF : (if null rest then [0x80] else enumAfter rest)
  [] -> [0x80]

enumBefore :: [Int] -> [Int]
enumBefore k = case k of
  (b : rest)
    | b >= 0x03 -> [b - 1]
    | b == 0x02 -> [0x01, 0x80]
    | otherwise -> 0x01 : enumBefore rest
  [] -> [0x80]

enumMidpoint :: [Int] -> [Int] -> [Int]
enumMidpoint lo hi =
  let pad i = if i < length lo then lo !! i else 0x01
      n = head [i | i <- [0 ..], pad i /= hi !! i]
      a = pad n
      b = hi !! n
   in if b - a >= 2
        then take n hi ++ [(a + b) `div` 2]
        else
          if length hi > n + 1
            then take (n + 1) hi
            else take n hi ++ [a] ++ (if n + 1 < length lo then enumAfter (drop (n + 1) lo) else [0x80])

enumKeyBetween :: Maybe [Int] -> Maybe [Int] -> [Int]
enumKeyBetween lo hi = case (lo, hi) of
  (Nothing, Nothing) -> [0x80]
  (Just l, Nothing) -> enumAfter l
  (Nothing, Just h) -> enumBefore h
  (Just l, Just h) -> enumMidpoint l h

addEnumValue :: Snapshot -> Name -> Bool -> String -> Maybe (Bool, String) -> IO Snapshot
addEnumValue snap name ine new pos = do
  t <- case M.lookup name (snTypes snap) of
    Nothing -> throwIO (sqlError "42704" ("type \"" ++ name ++ "\" does not exist"))
    Just t
      | tKind t /= KEnum -> throwIO (sqlError "42809" ("\"" ++ name ++ "\" is not an enum"))
      | otherwise -> pure t
  checkEnumLabel new
  let ls = tLabels t
  if new `elem` map fst ls
    then if ine then pure snap else throwIO (sqlError "42710" ("enum label \"" ++ new ++ "\" already exists"))
    else do
      let keys = map (keyBytes . snd) ls
          idxOf l = lookup l (zip (map fst ls) [0 :: Int ..])
      (lo, hi, at) <- case pos of
        Nothing -> pure (if null keys then Nothing else Just (last keys), Nothing, length ls)
        Just (before, nb) -> case idxOf nb of
          Nothing -> throwIO (sqlError "22023" ("\"" ++ nb ++ "\" is not an existing enum label"))
          Just i
            | before -> pure (if i > 0 then Just (keys !! (i - 1)) else Nothing, Just (keys !! i), i)
            | otherwise -> pure (Just (keys !! i), if i + 1 < length keys then Just (keys !! (i + 1)) else Nothing, i + 1)
      let k = enumKeyBetween lo hi
      when (length k > 255) $ throwIO (sqlError "54000" ("enum \"" ++ name ++ "\" has no room for a new label here"))
      let t' = t {tLabels = take at ls ++ [(new, keyString k)] ++ drop at ls}
      pure (refreshEnumType t' snap)

-- | Re-resolve every column, field and type that uses an enum after its label table changes
-- (enum.md §4).
refreshEnumType :: SqlType -> Snapshot -> Snapshot
refreshEnumType e snap =
  snap
    { snTypes = M.map (\t -> if tKind t == KEnum && tName t == tName e then e else swap t) (snTypes snap)
    , snTables = M.map (\tb -> tb {tblColumns = [c {colType = swap (colType c)} | c <- tblColumns tb]}) (snTables snap)
    }
  where
    swap t
      | tKind t == KEnum && tName t == tName e = e
      | otherwise = t {tElement = fmap swap (tElement t), tFields = [f {fieldType = swap (fieldType f)} | f <- tFields t]}

compositeDepth :: SqlType -> Int
compositeDepth t = case tKind t of
  KArray -> maybe 0 compositeDepth (tElement t)
  KComposite -> 1 + maximum (0 : map (compositeDepth . fieldType) (tFields t))
  _ -> 0

typeDependsOn :: Name -> SqlType -> Bool
typeDependsOn n t
  | tDomain t == Just n = True
  | otherwise = case tKind t of
  KDomain -> maybe False (typeDependsOn n . ddBase) (tDomainDef t)
  KArray -> maybe False (typeDependsOn n) (tElement t)
  KComposite -> tName t == Just n || any (typeDependsOn n . fieldType) (tFields t)
  KEnum -> tName t == Just n
  _ -> False

dropTypes :: Snapshot -> [Name] -> Bool -> Bool -> IO Snapshot
dropTypes snap0 names ifExists cascade = foldM one snap0 names
  where
    one snap n
      | not (M.member n (snTypes snap)) = if ifExists then pure snap else throwIO (sqlError "42704" ("type \"" ++ n ++ "\" does not exist"))
      | otherwise = do
          let used = any (any (typeDependsOn n . colType) . tblColumns) (M.elems (snTables snap)) || any (\t -> tName t /= Just n && maybe True (`notElem` names) (tName t) && typeDependsOn n t) (M.elems (snTypes snap)) || not (null (typeExprUsers snap names n))
          when used $ throwIO (sqlError (if cascade then "0A000" else "2BP01") ("cannot drop type " ++ n ++ " because other objects depend on it"))
          let views = [viewName v | v <- M.elems (snViews snap), (3, n) `elem` viewDeps v]
          snap' <- if null views then pure snap else if cascade then dropViews snap views False True else throwIO (sqlError "2BP01" ("cannot drop type " ++ n ++ " because other objects depend on it"))
          pure snap' {snTypes = M.delete n (snTypes snap')}

-- DML --------------------------------------------------------------------------------------------

tableOf :: Snapshot -> QName -> IO Table
tableOf snap qn
  | last qn `elem` catalogNames = throwIO (sqlError "42809" ("cannot modify system relation \"" ++ last qn ++ "\""))
  | Just db <- attachedOf snap qn = case lookupTable snap (attachKey db (last qn)) of
      Just t -> pure t
      Nothing -> throwIO (undefinedTable ("relation \"" ++ intercalate "." qn ++ "\" does not exist"))
  | length qn > 1 && head qn `notElem` ["main", "temp"] = throwIO (undefinedTable ("database \"" ++ head qn ++ "\" is not attached"))
  | otherwise = case lookupTable snap (last qn) of
      Just t
        | (length qn > 1 && head qn == "temp" && not (tblTemp t)) || (length qn > 1 && head qn == "main" && tblTemp t) ->
            throwIO (undefinedTable ("relation \"" ++ intercalate "." qn ++ "\" does not exist"))
      -- a version-skewed table's keys are of another collation version: no write (collation.md §12)
      Just t | tblName t `elem` snSkewed snap -> throwIO (sqlError "XX002" ("table \"" ++ tblName t ++ "\" has collated keys of another collation version; run the collation upgrade"))
      Just t -> pure t
      Nothing -> throwIO (undefinedTable ("relation \"" ++ last qn ++ "\" does not exist"))

defaultExpr :: Resolver -> Column -> IO Expression
defaultExpr r c = case colDefault c of
  Nothing -> case tDomain (colType c) of
    -- a column with no default of its own takes its domain's (domain.md §4.3)
    Just d -> do
      dt <- hkNamedType (rHooks r) d
      case dt >>= tDomainDef >>= ddDefault of
        Just txt -> do
          e <- either throwIO pure (parseExpression txt)
          resolveAssignmentFolded r e (stripDomain (colType c))
        Nothing -> pure (constExpr (nullOf (stripDomain (colType c))))
    Nothing -> pure (constExpr (nullOf (colType c)))
  Just (DefConst v) -> do
    v' <- if characterLimit (colType c)
            then castValue Nothing v (withoutModifiers (colType c)) >>= assignValue (colType c)
            else castValue Nothing v (colType c)
    if hasHostTypmod (colType c)
      then pure (mkExpr (colType c) (\m -> applyTypmods (Just m) False (colType c) v'))
      else pure (constExpr v')
  Just (DefExpr _ e) -> resolveAssignmentFolded r e (colType c)

insert :: QCtx -> Snapshot -> Statement -> IO (ExecResult, Snapshot)
insert ctx snap st = do
  let (listed, setTargets) = insertTargets st
  mv <- prepareViewWrite ctx {qcSnapshot = snap} (insTable st) WInsert listed setTargets
  case mv of
    Nothing -> do
      t <- tableOf snap (insTable st)
      when (isAttachedKey (tblName t) && isJust (insConflict st)) $
        throwIO (featureNotSupported "ON CONFLICT is not supported on an attached database's table")
      candidates <- insertSource ctx t st []
      insertWith ctx snap (tableScope t) t st candidates
    Just vt -> do
      let t = vtTable vt
          cols = tblColumns t
      conflict' <- forM (insConflict st) $ \cf -> do
        sets <- forM (zip (cfAssignments cf) (vtSetTargets vt ++ repeat 0)) $ \((n, e), b) -> do
          e' <- case e of
            Default -> viewSetDefault vt n
            _ -> pure e
          pure (colName (cols !! b), e')
        pure cf {cfAssignments = if cfNothing cf then cfAssignments cf else sets}
      let st' = st {insTable = [tblName t], insColumns = if insDefaults st then [] else [colName (cols !! i) | i <- vtTargets vt], insConflict = conflict'}
      defs <- forM (vtDefaults vt) $ \(b, (vn, cn, txt)) -> (,) b <$> viewDefaultExpr vn cn (fromMaybe "" txt)
      candidates <- insertSource ctx t st' defs
      insertWith ctx snap (viewTScope vt) t st' candidates

-- | An INSERT's target columns (Nothing: every column) and its ON CONFLICT DO UPDATE SET columns.
insertTargets :: Statement -> (Maybe [Name], [Name])
insertTargets st =
  ( if insDefaults st then Just [] else if null (insColumns st) then Nothing else Just (insColumns st)
  , case insConflict st of
      Just cf | not (cfNothing cf) -> map fst (cfAssignments cf)
      _ -> []
  )

insertSource :: QCtx -> Table -> Statement -> [(Int, Expr)] -> IO (([Value] -> IO ()) -> IO ())
insertSource ctx t st viewDefs = do
  when (insDefaults st && (not (null (insColumns st)) || isJust (insOverriding st))) $ throwIO (syntaxError "DEFAULT VALUES cannot have a column list")
  targets <- if null (insColumns st) then pure [0 .. length (tblColumns t) - 1] else forM (insColumns st) $ \n -> case tableColumnIndex t n of
    Just i -> pure i
    Nothing -> throwIO (undefinedColumn ("column \"" ++ n ++ "\" of relation \"" ++ displayName (tblName t) ++ "\" does not exist"))
  when (length (nub targets) /= length targets) $ throwIO (sqlError "42701" "column specified more than once")
  frame <- newFrame
  r <- newResolver (qcArgs ctx) [] frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  generatedInsertCheck t st targets viewDefs
  gen <- prepareGenerated ctx t
  let m = qcMeter ctx
      cols = tblColumns t
  case insQuery st of
    Nothing -> do
      let rows = if insDefaults st then [[]] else insRows st
      exprRows <- forM rows $ \row -> do
        unless (insDefaults st) $ when (length row /= length targets) $ throwIO (syntaxError (if length row > length targets then "INSERT has more expressions than target columns" else "INSERT has more target columns than expressions"))
        let assigned = M.fromList (zip targets row)
        forM (zip [0 ..] cols) $ \(i, c) -> case M.lookup i assigned of
          Just Default -> fill r i c
          Just e
            | colIdentity c /= 0 && insOverriding st == Just "user" -> defaultExpr r c
            | otherwise -> do
                when (colIdentity c == 2 && insOverriding st /= Just "system") $ throwIO (identityAlways c)
                resolveAssignmentFolded r e (colType c)
          Nothing -> fill r i c
      pure $ \emit -> do
        runInits ctx m
        forM_ exprRows $ \es -> do
          guard m
          mapM (\e -> exRun e m) es >>= gen Nothing >>= emit
    Just q0 -> do
      -- a bare string literal or parameter item of a plain select list takes its target column's
      -- type (grammar.md §24, api.md §5)
      let q = adaptInsertItems [colType (cols !! i) | i <- targets] q0
      -- a clock-relative date special in the select list is text data, not cast syntax: it
      -- reads through date_in without the specials and traps (date.md §6)
      case q0 of
        SSelect sel -> forM_ (zip (selItems sel) [colType (cols !! i) | i <- targets]) $ \(it, ct) -> case itemExpr it of
          Lit LString s | tKind ct == KDate && isClockDate s -> throwR (parseDate s) >> pure ()
          _ -> pure ()
        _ -> pure ()
      p <- planStatement ctx q
      forM_ (qcProbes ctx) $ \dp -> writeIORef (dpSource dp) (plExplain p)
      when (length (plTypes p) /= length targets) $ throwIO (syntaxError "INSERT has more target columns than expressions")
      sframe <- newFrame
      let bs = [binding [] ("column" ++ show i) ty | (i, ty) <- zip [0 :: Int ..] (plTypes p)]
      sr <- newResolver (qcArgs ctx) bs sframe Nothing (queryHooks ctx) (Just m)
      projection <- forM (zip [0 ..] cols) $ \(i, c) -> case lookup i (zip targets [0 :: Int ..]) of
        Just _ | colIdentity c /= 0 && insOverriding st == Just "user" -> defaultExpr r c
        Just srcIdx -> do
          when (colIdentity c == 2 && insOverriding st /= Just "system") $ throwIO (identityAlways c)
          resolveAssignment sr (ColName ["column" ++ show srcIdx]) (colType c)
        Nothing -> fill r i c
      pure $ \emit -> do
        runInits ctx m
        runPlan p m $ \row -> do
          -- the source rows stay charged until the statement ends (memory.md §5.3)
          when (memActive m) $ admitBytes m "insert source row" (rowBytes row)
          setFrame sframe row
          mapM (\e -> exRun e m) projection >>= gen Nothing >>= emit
          pure True
  where
    -- an omitted or DEFAULT column: a view column default (a supplied value), else the column's own
    fill r i c = case lookup i viewDefs of
      Just e
        | colIdentity c /= 0 && insOverriding st == Just "user" -> defaultExpr r c
        | otherwise -> do
            when (colIdentity c == 2 && insOverriding st /= Just "system") $ throwIO (identityAlways c)
            resolveAssignmentFolded r e (colType c)
      Nothing -> defaultExpr r c

insertWith :: QCtx -> Snapshot -> TScope -> Table -> Statement -> (([Value] -> IO ()) -> IO ()) -> IO (ExecResult, Snapshot)
insertWith ctx snap sc t st candidates = do
  let m = qcMeter ctx
  check <- newChecks ctx sc
  fns <- indexKeyFns ctx t
  conflict <- forM (insConflict st) $ \cf -> newUpsert ctx sc t st cf fns check
  ret <- newReturning ctx sc (insAlias st) (insReturning st) False
  case conflict of
    Nothing -> do
      rowsRef <- newIORef []
      candidates (\vals -> modifyIORef' rowsRef (vals :))
      rows <- reverse <$> readIORef rowsRef
      t' <- foldM (\tb vals -> do
          (tb', key) <- insertRowK ctx fns tb vals
          check vals
          exclusionCheck ctx tb' [(vals, key)]
          retAdd (qcMeter ctx) ret Nothing (Just vals)
          pure tb') t rows
      filled <- mapM finishIndexGist (tblIndexes t')
      let snap' = if null rows then snap else putTable t' {tblIndexes = filled} snap
      syncWrites m snap'
      fkCheck ctx snap' (\s -> childCheck s t' allColumns rows)
      out <- retFinish m ret
      pure (out, snap')
    Just up -> do
      candidates (upsertAccept ctx up ret)
      t' <- upsertFinish ctx up
      insK <- reverse <$> readIORef (upInserts up)
      updK <- reverse <$> readIORef (upUpdates up)
      exclusionCheck ctx t' (insK ++ [(v, k) | (v, _, k) <- updK])
      ins <- map fst <$> readIORef (upInserts up)
      upd <- map (\(v, _, _) -> v) <$> readIORef (upUpdates up)
      let snap1 = putTable t' snap
      syncWrites m snap1
      fkCheck ctx snap1 (\s -> childCheck s t' allColumns (reverse ins ++ reverse upd))
      pairs <- reverse <$> readIORef (upOld up)
      run <- rootRun
      snap' <- if null pairs then pure snap1 else parentUpdated ctx run snap1 (tblName t) pairs
      fkCheck ctx snap' (flushRun ctx run)
      out <- retFinish m ret
      pure (out, snap')
  where
    allColumns = [0 .. length (tblColumns t) - 1]

-- ON CONFLICT ---------------------------------------------------------------------------------------

-- | An arbiter: the primary key (Nothing) or a unique index, with the keys this statement wrote.
data Arbiter = Arbiter {arIndex :: Maybe (Index, IxKeyFn), arAffected :: IORef (M.Map B.ByteString ())}

data Upsert = Upsert
  { upTable :: Table
  , upConflict :: Conflict
  , upFns :: [IxKeyFn]
  , upArbiters :: [Arbiter]
  , upFrame :: Frame
  , upTargets :: [Int]
  , upAssigns :: [Expression]
  , upWhere :: Maybe Expression
  , upRemaining :: IORef Tree
  , upRowId :: IORef Integer
  , upInserts :: IORef [([Value], B.ByteString)]
  , upUpdates :: IORef [([Value], B.ByteString, B.ByteString)]
  , upAddChanges :: IORef [[[IxChange]]]
  , upUpdChanges :: IORef [[[IxChange]]]
  , upPaired :: IORef Bool
  , upRekeyed :: IORef Bool
  , upOld :: IORef [([Value], [Value])] -- ^ (old, new) of each DO UPDATE row
  , upExFrame :: Maybe Frame -- ^ a view target's excluded frame (its excluded.c columns are virtual)
  , upCheck :: [Value] -> IO () -- ^ the check-option checks of a write through a view
  , upExcl :: [Index] -- ^ the exclusion constraints a DO NOTHING arbitrates
  , upVisible :: [Value] -> IO () -- ^ a view target's conflicting-row visibility (views.md §15.7)
  }

primaryKeyName :: Name -> Name
primaryKeyName t = fit t ++ "_pkey"
  where
    fit x = if B.length (encode x) > 58 then fit (init x) else x

newUpsert :: QCtx -> TScope -> Table -> Statement -> Conflict -> [IxKeyFn] -> ([Value] -> IO ()) -> IO Upsert
newUpsert ctx sc t st cf fns check = do
  let visibility = case tsView sc of
        Nothing -> pure (\_ -> pure ())
        Just vt -> do
          vframe <- newFrame
          cs <- viewVisibility vt vframe
          pure (runViewVisibility (qcMeter ctx) vframe cs)
  let m = qcMeter ctx
      label = fromMaybe (tsName sc) (insAlias st)
      cols = tblColumns t
  arbIxs <- chooseArbiters ctx sc t st cf
  let exclArbiters
        | not (cfNothing cf) = []
        | null (cfColumns cf) && isNothing (cfConstraint cf) = [ix | ix <- tblIndexes t, not (null (ixExclude ix))]
        | Just cn <- cfConstraint cf = [ix | ix <- tblIndexes t, ixName ix == cn, not (null (ixExclude ix))]
        | otherwise = []
  arbiters <- forM arbIxs $ \ai -> do
    fn <- forM ai $ \ix -> (,) ix <$> indexKeyFn ctx t ix
    Arbiter fn <$> newIORef M.empty
  frame <- newFrame
  exFrame <- case tsView sc of
    Nothing -> pure Nothing
    Just _ -> Just <$> newFrame
  let excluded = [b {bQualifiedOnly = True, bStats = Nothing, bColl = collNone} | b <- tableBindings t (Just "excluded")]
  (bs0, virt0) <- tsOpen sc frame (insAlias st)
  (exBs, exVirt) <- case exFrame of
    Nothing -> pure (excluded, IM.empty)
    Just fe -> do
      (b, v) <- tsOpen sc fe (Just "excluded")
      pure ([x {bQualifiedOnly = True} | x <- b], v)
  r0 <- newResolver (qcArgs ctx) (bs0 ++ exBs) frame Nothing (queryHooks ctx) (Just m)
  let r = r0 {rVirtual = IM.union virt0 (IM.mapKeys (+ length bs0) exVirt)}
  when (label == "excluded") $ mapM_ ambiguousExcluded (map snd (cfAssignments cf) ++ maybe [] pure (cfWhere cf))
  assigns <- foldM (\acc (n, e) -> do
      i <- maybe (throwIO (undefinedColumn ("column \"" ++ n ++ "\" of relation \"" ++ displayName (tblName t) ++ "\" does not exist"))) pure (tableColumnIndex t n)
      when (i `elem` map fst acc) $ throwIO (syntaxError ("multiple assignments to same column \"" ++ n ++ "\""))
      let c = cols !! i
          isDefault = case e of
            Default -> True
            _ -> False
      when ((colIdentity c == 2 || isJust (colGenerated c)) && not isDefault) $ throwIO (sqlError "428C9" ("column \"" ++ n ++ "\" can only be updated to DEFAULT"))
      x <- if isDefault then defaultExpr r c else resolveAssignmentFolded r e (colType c)
      pure (if isJust (colGenerated c) then acc else acc ++ [(i, x)])) [] (cfAssignments cf)
  wh <- forM (cfWhere cf) $ \w -> do
    e <- writtenPredicate r w
    when (exType e /= tBool) $ throwIO (typeMismatch "argument of WHERE must be type boolean")
    pure e
  Upsert t cf fns arbiters frame (map fst assigns) (map snd assigns) wh
    <$> newIORef (tblRows t) <*> newIORef (tblNextRowId t) <*> newIORef [] <*> newIORef [] <*> newIORef [] <*> newIORef [] <*> newIORef True <*> newIORef False <*> newIORef [] <*> pure exFrame <*> pure check <*> pure exclArbiters <*> visibility

ambiguousExcluded :: Expr -> IO ()
ambiguousExcluded e = do
  case e of
    ColName ("excluded" : _ : _) -> throwIO (sqlError "42P09" "table reference \"excluded\" is ambiguous")
    _ -> pure ()
  mapM_ ambiguousExcluded (children e)

chooseArbiters :: QCtx -> TScope -> Table -> Statement -> Conflict -> IO [Maybe Index]
chooseArbiters ctx sc t st cf
  | null (cfColumns cf) && isNothing (cfConstraint cf) = do
      unless (cfNothing cf) $ throwIO (sqlError "42601" "ON CONFLICT DO UPDATE requires inference specification or constraint name")
      pure ([Nothing | not (null (tblPrimaryKey t))] ++ [Just ix | ix <- tblIndexes t, ixUnique ix])
  | Just cn <- cfConstraint cf, isJust (tsView sc) = throwIO (sqlError "42704" ("constraint \"" ++ cn ++ "\" for table \"" ++ tsName sc ++ "\" does not exist"))
  | Just cn <- cfConstraint cf, any (\ix -> ixName ix == cn && not (null (ixExclude ix))) (tblIndexes t) =
      if cfNothing cf then pure [] else throwIO (sqlError "42809" "ON CONFLICT DO UPDATE not supported with exclusion constraints")
  | Just cn <- cfConstraint cf =
      if not (null (tblPrimaryKey t)) && cn == primaryKeyName (tblName t)
        then pure [Nothing]
        else case [ix | ix <- tblIndexes t, ixUnique ix, ixConstraint ix, ixName ix == cn] of
          (ix : _) -> pure [Just ix]
          [] -> throwIO (sqlError "42704" ("constraint \"" ++ cn ++ "\" for table \"" ++ displayName (tblName t) ++ "\" does not exist"))
  | otherwise = do
      -- each element resolves in the target's scope (a view's columns over the base row), in order:
      -- its ordering (42P10), the element (42703 …), then its decorations (42704) (upsert.md §2)
      frame <- newFrame
      r <- do
        (bs, virt) <- tsOpen sc frame (insAlias st)
        r0 <- newResolver [] bs frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
        pure r0 {rVirtual = virt}
      let subq x = case x of
            Subquery _ -> True
            Exists _ -> True
            In _ _ (Just _) _ -> True
            Quantified _ _ _ _ (Just _) -> True
            _ -> any subq (children x)
          aggs x = not (null (collectAggregates x))
          wins x = not (null (collectWindowCalls x))
          params x = case x of
            Param i -> Just i
            _ -> listToMaybe (mapMaybe params (children x))
          admit what x = do
            when (subq x) $ throwIO (featureNotSupported ("cannot use subquery in index " ++ what))
            forM_ (params x) $ \i -> throwIO (sqlError "42P02" ("there is no parameter $" ++ show i))
            when (wins x) $ throwIO (sqlError "42P20" ("window functions are not allowed in index " ++ what))
            when (aggs x) $ throwIO (sqlError "42803" ("aggregate functions are not allowed in index " ++ what))
      els <- forM (cfColumns cf) $ \(el, coll, opc, ordered) -> do
        when ordered $ throwIO (sqlError "42P10" "ASC/DESC is not allowed in ON CONFLICT clause")
        admit "expressions" el
        e <- unmetered (qcMeter ctx) (resolve r el Nothing)
        forM_ coll $ \c -> either throwIO (\_ -> pure ()) (envCollationM (qcMeter ctx) c)
        forM_ opc $ \o -> unless (o `elem` btreeOpclasses) $ throwIO (sqlError "42704" ("operator class \"" ++ o ++ "\" does not exist for access method \"btree\""))
        pure $ case (exNode e, exFolded e) of
          (NColumn i, Nothing) | i < length (tblColumns t) -> (Left i, coll, opc)
          _ -> (Right e, coll, opc)
      -- then the WHERE index_predicate, in the same scope: a subquery is 0A000, a parameter 42P02,
      -- a column 42703, an aggregate 42803, a window function 42P20
      resolvedWhere <- forM (cfPredicate cf) $ \p -> do
        admit "predicates" p
        unmetered (qcMeter ctx) (resolve r p Nothing)
      ixPreds <- resolveIndexPredicates (queryHooks ctx) t
      let colEls = [(i, coll, opc) | (Left i, coll, opc) <- els]
          exprEls = [(e, coll, opc) | (Right e, coll, opc) <- els]
          colSet = nub (sortOn id [i | (i, _, _) <- colEls])
          colDecorOk (i, coll, opc) =
            let ty = colType (tblColumns t !! i)
             in maybe True (\c -> c == colCollation (tblColumns t !! i) && collatable ty) coll
                  && maybe True (\o -> o == opclassOf ty || (o == "varchar_ops" && opclassOf ty == "text_ops")) opc
          exprDecorOk (e, coll, opc) =
            maybe True (\c -> collatable (exType e) && fromMaybe "C" (Jed.Expr.cName (exColl e)) == c) coll
              && maybe True (\o -> o == opclassOf (exType e) || (o == "varchar_ops" && opclassOf (exType e) == "text_ops")) opc
          decorOk = all colDecorOk colEls && all exprDecorOk exprEls
          implied ix p = case (resolvedWhere, p) of
            (_, Nothing) -> True
            (Just w, Just ip) -> partialImplied (conjunctsOf w) (Just ip)
            _ -> False
          inferable (ix, p) =
            let keyExprs = [ke | (k, Just ke) <- zip (ixKeys ix) (ixKeyExprs ix ++ repeat Nothing), ikColumn k < 0]
                plainCols = nub (sortOn id [ikColumn k | k <- ixKeys ix, ikColumn k >= 0])
             in ixUnique ix && ixKind ix == 0 && null (ixExclude ix)
                  && plainCols == colSet
                  && length keyExprs == length [k | k <- ixKeys ix, ikColumn k < 0]
                  && all (\(e, _, _) -> any (structEq e) keyExprs) exprEls
                  && all (\ke -> any (\(e, _, _) -> structEq e ke) exprEls) keyExprs
                  && implied ix p
          pkArbiter = [Nothing | decorOk, null exprEls, not (null colSet), colSet == nub (sortOn id (tblPrimaryKey t))]
          ixArbiters = [Just ix | decorOk, (ix, p) <- sortOn (ixName . fst) ixPreds, inferable (ix, p)]
      case pkArbiter ++ ixArbiters of
        [] -> throwIO (sqlError "42P10" "there is no unique or exclusion constraint matching the ON CONFLICT specification")
        arbs -> pure arbs
  where
    predicateMatches (Just p) (Just (_, ip)) = conjuncts (unwrap ip) `allIn` conjuncts (unwrap p)
    predicateMatches _ _ = False
    allIn xs ys = all (`elem` ys) xs

-- | jed's B-tree operator classes (upsert.md §2): each scalar's default (scalars.toml), the
-- container classes, and varchar_ops (text_ops' alias).
btreeOpclasses :: [String]
btreeOpclasses = [o | (_, _, _, o) <- scalarFacts, o /= ""] ++ ["array_ops", "range_ops", "record_ops", "varchar_ops"]

opclassOf :: SqlType -> String
opclassOf ty = case tKind ty of
  KArray -> "array_ops"
  KRange -> "range_ops"
  KComposite -> "record_ops"
  _ -> head ([o | (cid, _, _, o) <- scalarFacts, cid == typeName (withoutModifiers ty)] ++ [""])

arbiterKey :: Table -> Arbiter -> [Value] -> IO (Maybe B.ByteString)
arbiterKey t ar vals = case arIndex ar of
  Nothing -> Just <$> either throwIO pure (storageKey t vals 0)
  Just (_, fn) -> fmap (\es -> case es of (x : _) -> ieUnique x; [] -> Nothing) (fn vals B.empty)

arbiterExisting :: Upsert -> Arbiter -> Maybe B.ByteString -> IO (Maybe Entry)
arbiterExisting _ _ Nothing = pure Nothing
arbiterExisting up ar (Just prefix) = do
  remaining <- readIORef (upRemaining up)
  case arIndex ar of
    Nothing -> pure (treeGet remaining prefix)
    Just (ix, _) -> do
      let hits = treeRange (ixTree ix) (Just (prefix, True)) (fmap (\u -> (u, False)) (prefixAfter prefix))
          rows = [e | h <- hits, Just e <- [treeGet remaining (B.drop (B.length prefix) (eKey h))]]
      pure (case rows of
              (e : _) -> Just e
              [] -> Nothing)

upsertAccept :: QCtx -> Upsert -> Maybe Ret -> [Value] -> IO ()
upsertAccept ctx up ret proposed = do
  let m = qcMeter ctx
      t = upTable up
  guard m
  validateRow ctx t proposed
  earlier <- map fst <$> readIORef (upInserts up)
  excluded <- or <$> mapM (\ix -> exclusionConflict ctx t ix proposed earlier) (upExcl up)
  unless excluded $ upsertProceed ctx up ret proposed

upsertProceed :: QCtx -> Upsert -> Maybe Ret -> [Value] -> IO ()
upsertProceed ctx up ret proposed = do
  let m = qcMeter ctx
      t = upTable up
  -- the arbiters in order: the first on which the proposal conflicts, with a stored row or with a
  -- row this statement affected, decides (upsert.md §3 steps 1-3)
  let search [] = pure (Nothing, False)
      search (ar : rest) = do
        k <- arbiterKey t ar proposed
        ex <- arbiterExisting up ar k
        case ex of
          Just e -> pure (Just e, False)
          Nothing -> do
            aff <- readIORef (arAffected ar)
            if maybe False (`M.member` aff) k then pure (Nothing, True) else search rest
  (existing, affected) <- search (upArbiters up)
  if cfNothing (upConflict up) && (isJust existing || affected)
    then pure ()
    else do
      when (isNothing existing && affected) $ throwIO (sqlError "21000" "ON CONFLICT DO UPDATE command cannot affect row a second time")
      proceed <- case existing of
        Nothing -> pure (Just (proposed, Nothing))
        Just e -> do
          old <- tableRowValues t e
          upVisible up old
          case upExFrame up of
            Nothing -> setFrame (upFrame up) (old ++ proposed)
            Just fe -> setFrame (upFrame up) old >> setFrame fe proposed
          ok <- case upWhere up of
            Nothing -> pure True
            Just w -> do
              v <- exRun w m
              pure (not (isNull v) && boolOf v)
          if not ok
            then pure Nothing
            else do
              news <- forM (zip (upTargets up) (upAssigns up)) $ \(i, x) -> (,) i <$> exRun x m
              gen <- prepareGenerated ctx t
              vals <- gen (Just (upTargets up)) [maybe v id (lookup i news) | (i, v) <- zip [0 ..] old]
              validateRow' (\i -> i `elem` upTargets up || isJust (colGenerated (tblColumns t !! i))) ctx t vals
              upCheck up vals
              modifyIORef' (upRemaining up) (\tr -> either (const tr) id (treeRemove tr (eKey e)))
              pure (Just (vals, Just (old, eKey e)))
      when (isNothing existing) $ upCheck up proposed
      forM_ proceed $ \(vals, oldInfo) -> do
        rowId <- readIORef (upRowId up)
        newKey <- case oldInfo of
          Just (_, ok) | null (tblPrimaryKey t) -> pure ok
          _ -> either throwIO pure (storageKey t vals rowId)
        case oldInfo of
          Just (_, ok) | ok /= newKey -> writeIORef (upRekeyed up) True >> writeIORef (upPaired up) False
          _ -> pure ()
        when (isNothing oldInfo && null (tblPrimaryKey t)) $ writeIORef (upRowId up) (rowId + 1)
        case oldInfo of
          Nothing -> do
            modifyIORef' (upInserts up) ((vals, newKey) :)
            cs <- stageIndexChanges (upFns up) Nothing (Just (vals, newKey))
            modifyIORef' (upAddChanges up) (cs :)
          Just (old, ok) -> do
            modifyIORef' (upUpdates up) ((vals, ok, newKey) :)
            modifyIORef' (upOld up) ((old, vals) :)
            cs <- stageIndexChanges (upFns up) (Just (old, ok)) (Just (vals, newKey))
            modifyIORef' (upUpdChanges up) (cs :)
        forM_ (upArbiters up) $ \ar -> do
          k <- arbiterKey t ar vals
          forM_ k $ \key -> modifyIORef' (arAffected ar) (M.insert key ())
        retAdd (qcMeter ctx) ret (fmap fst oldInfo) (Just vals)

upsertFinish :: QCtx -> Upsert -> IO Table
upsertFinish ctx up = do
  let t = upTable up
      m = qcMeter ctx
  inserts <- reverse <$> readIORef (upInserts up)
  updates <- reverse <$> readIORef (upUpdates up)
  if null inserts && null updates
    then pure t
    else do
      rekeyed <- readIORef (upRekeyed up)
      remaining <- readIORef (upRemaining up)
      phys0 <- if rekeyed then either throwIO pure (foldM (\tr (_, ok, _) -> treeRemove tr ok) (tblRows t) updates) else pure (tblRows t)
      let staged = [(v, k) | (v, k) <- inserts] ++ [(v, k) | (v, _, k) <- updates]
      putsRef <- newIORef []
      (_, phys) <- foldM (\(tr, ph) (vals, key) -> do
          when (isJust (treeGet tr key)) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ primaryKeyName (tblName t) ++ "\""))
          row <- planRow (Just m) pageSizeDefault key vals Nothing Nothing (tblPrimaryKey t)
          tr' <- either throwIO pure (treePut tr (Entry key row))
          ph' <- either throwIO pure (treePut ph (Entry key row))
          modifyIORef' putsRef (Entry key row :)
          pure (tr', ph')) (remaining, phys0) staged
      puts <- reverse <$> readIORef putsRef
      rowId <- readIORef (upRowId up)
      paired <- readIORef (upPaired up)
      adds <- perIndex (length (tblIndexes t)) . reverse <$> readIORef (upAddChanges up)
      upds <- perIndex (length (tblIndexes t)) . reverse <$> readIORef (upUpdChanges up)
      ixs <- forM (zip3 (tblIndexes t) adds upds) $ \(ix, add, upd) -> do
        let putAll tr cs = foldM (\x (IxChange _ n) -> maybe (Right x) (entryPut ix x) n) tr cs
            pairedOn tr = foldM (\x (IxChange o n) -> do
                                    x1 <- maybe (Right x) (entryDel ix x) o
                                    maybe (Right x1) (entryPut ix x1) n) tr upd
        if paired && not (ixUnique ix)
          then do
            tr <- either throwIO pure (putAll (ixTree ix) add >>= pairedOn)
            editIndexGist m True ix (add ++ upd) tr
          else do
            removed <- either throwIO pure (foldM (\x (IxChange o _) -> maybe (Right x) (entryDel ix x) o) (ixTree ix) upd)
            v1 <- foldM (\ix' (IxChange _ n) -> maybe (pure ix') (indexPut ix') n) ix {ixTree = removed} add
            v2 <- foldM (\ix' (IxChange _ n) -> maybe (pure ix') (indexPut ix') n) v1 upd
            if paired then either throwIO (\tr -> pure ix {ixTree = tr}) (putAll (ixTree ix) add >>= pairedOn) else editIndexGist m False ix (add ++ upd) (ixTree v2)
      pure (stageWrites m t [ok | (_, ok, _) <- updates] puts (zipWith (++) adds upds) t {tblRows = phys, tblNextRowId = rowId, tblIndexes = ixs})

identityAlways :: Column -> SqlError
identityAlways c = sqlError "428C9" ("cannot insert a non-DEFAULT value into column \"" ++ colName c ++ "\"")

-- Pending writes (memory.md §7) ----------------------------------------------------------------

-- | Stage one write phase's record versions into the table's pending balance: the removed row keys
-- return their staged versions, each written row and index entry adds its stored bytes. A GIN
-- index stores posting runs, so its staged records are the runs the phase replaced.
stageWrites :: Meter -> Table -> [B.ByteString] -> [Entry] -> [[IxChange]] -> Table -> Table
stageWrites m old removed puts perIx t0 =
  let net = memActive m
      t1 = foldl (\t k -> unstageRecord "" k t) t0 removed
      t2 = foldl (\t (Entry k row) -> stageRecord net "" k (recordStored (tblPrimaryKey t) k row) t) t1 puts
      ixPut ix t e = stageRecord net (ixName ix) (ieKey e) (fromIntegral (B.length (ieKey e))) t
      one t (ix, cs)
        | ixKind ix == 1 = case [o | o <- tblIndexes old, ixName o == ixName ix] of
            (o : _) -> ginDiff net ix (ixTree o) t
            [] -> t
        | otherwise = foldl (\x (IxChange o n) -> let x1 = maybe x (\e -> unstageRecord (ixName ix) (ieKey e) x) o in maybe x1 (ixPut ix x1) n) t cs
   in foldl one t2 (zip (tblIndexes t2) (perIx ++ repeat []))

-- | A GIN index's staged runs: the records it holds now that it did not before are staged; those it
-- no longer holds return theirs.
ginDiff :: Bool -> Index -> Tree -> Table -> Table
ginDiff net ix before t =
  let oldKeys = M.fromList [(eKey e, ()) | e <- treeEntries before]
      cur = maybe (ixTree ix) ixTree (lookupIx t)
      newKeys = M.fromList [(eKey e, ()) | e <- treeEntries cur]
      t1 = foldl (\x k -> unstageRecord (ixName ix) k x) t (M.keys (M.difference oldKeys newKeys))
   in foldl (\x k -> stageRecord net (ixName ix) k (fromIntegral (B.length k)) x) t1 (M.keys (M.difference newKeys oldKeys))
  where
    lookupIx tb = case [i | i <- tblIndexes tb, ixName i == ixName ix] of
      (i : _) -> Just i
      [] -> Nothing

-- | A store built whole (an index build, a table rewrite) stages every record it holds.
stageBuiltIndex :: Meter -> Index -> Table -> Table
stageBuiltIndex m ix t =
  let t1 = t {tblStagedKeys = M.filterWithKey (\(n, _) _ -> n /= ixName ix) (tblStagedKeys t)}
   in foldl (\x e -> stageRecord (memActive m) (ixName ix) (eKey e) (fromIntegral (B.length (eKey e))) x) t1 (treeEntries (ixTree ix))

-- | The within-statement pending-write check after a write phase (memory.md §7.3).
syncWrites :: Meter -> Snapshot -> IO ()
syncWrites m sn = syncPending m (snapshotPending sn)

-- | Validate and store one row: NOT NULL, CHECK, primary-key and unique-index uniqueness.
insertRow :: QCtx -> [IxKeyFn] -> Table -> [Value] -> IO Table
insertRow ctx fns t vals = fst <$> insertRowK ctx fns t vals

insertRowK :: QCtx -> [IxKeyFn] -> Table -> [Value] -> IO (Table, B.ByteString)
insertRowK ctx fns t vals = do
  let m = qcMeter ctx
  guard m
  validateRow ctx t vals
  key <- either throwIO pure (storageKey t vals (tblNextRowId t))
  when (isJust (treeGet (tblRows t) key)) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ displayName (tblName t) ++ "_pkey\""))
  ixsE <- forM (zip fns (tblIndexes t)) $ \(fn, ix) -> do
    es <- fn vals key
    ix' <- foldM indexPut ix es
    edited <- case ixGistTree ix of
      Nothing -> pure ix'
      Just _ -> editIndexGist m True ix [IxChange Nothing (Just e) | e <- es] (ixTree ix')
    pure (edited, es)
  row <- planRow (Just m) pageSizeDefault key vals Nothing Nothing (tblPrimaryKey t)
  tree' <- either throwIO pure (treePut (tblRows t) (Entry key row))
  let t' = t {tblRows = tree', tblIndexes = map fst ixsE, tblNextRowId = if null (tblPrimaryKey t) then tblNextRowId t + 1 else tblNextRowId t}
  pure (stageWrites m t [] [Entry key row] [[IxChange Nothing (Just e) | e <- es] | (_, es) <- ixsE] t', key)

validateRow :: QCtx -> Table -> [Value] -> IO ()
validateRow = validateRow' (const True)

-- | Row validation; the columns the predicate picks run their domain check plans first (domain.md §4).
validateRow' :: (Int -> Bool) -> QCtx -> Table -> [Value] -> IO ()
validateRow' domains ctx t vals = do
  forM_ (zip3 [0 ..] (tblColumns t) vals) $ \(i, c, v) -> when (domains i && hasDomain (colType c) && not (colVirtual c)) $ do
    plan <- hkDomainPlan (queryHooks ctx) (colType c)
    forM_ plan $ \f -> f (qcMeter ctx) v
  -- a virtual NOT NULL column evaluates its expression over the row (generated-columns.md §3.1)
  virt <-
    if any (\c -> colVirtual c && colNotNull c) (tblColumns t)
      then do
        frame <- newFrame
        r <- newResolver [] (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
        setFrame frame vals
        pure (\c -> resolve r (ColName [colName c]) Nothing >>= \e -> exRun e (qcMeter ctx))
      else pure (\_ -> pure (nullOf tUnknown))
  forM_ (zip (tblColumns t) vals) $ \(c, v0) -> when (colNotNull c) $ do
    v <- if colVirtual c then virt c else pure v0
    when (isNull v) $ throwIO (sqlError "23502" ("null value in column \"" ++ colName c ++ "\" of relation \"" ++ displayName (tblName t) ++ "\" violates not-null constraint"))
  unless (null (tblChecks t)) $ do
    frame <- newFrame
    r <- newResolver [] (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
    setFrame frame vals
    forM_ (tblChecks t) $ \c -> do
      e <- resolveFolded r (chkExpr c) (Just tBool)
      v <- exRun e (qcMeter ctx)
      when (not (isNull v) && not (boolOf v)) $ throwIO (sqlError "23514" ("new row for relation \"" ++ displayName (tblName t) ++ "\" violates check constraint \"" ++ chkName c ++ "\""))

-- | An index entry builder: the entry key (ordered slots, then the storage key) and, for a unique
-- index whose key holds no NULL, the slot prefix that must not repeat. Nothing for a row a
-- partial index's predicate excludes. Key evaluation is unmetered (Java Indexes.Evaluator).
type IxKeyFn = [Value] -> B.ByteString -> IO [IxEntry]

-- | One logical index entry: its key (ordered slots or a GIN term, then the storage key), the
-- unique prefix that must not repeat, and the storage key's length (a GIN entry's split point).
data IxEntry = IxEntry {ieKey :: B.ByteString, ieUnique :: Maybe B.ByteString, ieSkey :: Int}

indexKeyFn :: QCtx -> Table -> Index -> IO IxKeyFn
indexKeyFn ctx t ix
  | ixKind ix == 2 = do
      let ops = [gistOpFor (ikType k) | k <- ixKeys ix]
      frame <- newFrame
      resolver <- newResolver [] (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just m)
      pred' <- forM (ixPredicate ix) (writtenPredicate resolver . snd)
      keys <- forM (ixKeys ix) $ \k -> forM (ikExpr k) $ \(_, expr) -> do
        resolved <- resolve resolver expr Nothing
        when (exType resolved /= ikType k) $ throwIO (featureNotSupported "GiST expression result type changed")
        pure resolved
      pure $ \vals storage -> unmetered m $ do
            setFrame frame vals
            ok <- case pred' of
              Nothing -> pure True
              Just p -> exRun p m >>= \v -> pure (not (isNull v) && boolOf v)
            -- A NULL component omits the entry. Later keys can trap.
            let components [] = pure []
                components ((k, expr) : rest) = do
                  v <- maybe (pure (vals !! ikColumn k)) (\e -> exRun e m) expr
                  if isNull v then pure [v] else (v :) <$> components rest
            vs <- if ok then components (zip (ixKeys ix) keys) else pure []
            if any isNull vs || not ok
              then pure []
              else do
                bounds <- forM vs $ \v -> case vDatum v of
                  DRange r -> pure (GRange r)
                  -- a host opclass's leaf key; over 1024 bytes is 54000 (host-types.md §7.1)
                  DBytes b | Just g <- hostInfo (vType v) >>= hiGist -> do
                    let lk = grLeafKey g b
                    when (B.length lk > 1024) $ throwIO (sqlError "54000" ("index row size " ++ show (B.length lk) ++ " exceeds maximum 1024 for index \"" ++ ixName ix ++ "\""))
                    pure (GHost (grUnion g) lk)
                  _ -> either throwIO (\k -> pure (GScalar k k)) (encodeKey v)
                pure [IxEntry (gistLeafEntry ops bounds storage) Nothing (B.length storage)]
  | ixKind ix == 1 =
      let multi = length (ixKeys ix) > 1
       in pure $ \vals storage ->
            pure
              [ IxEntry (B.append term storage) Nothing (B.length storage)
              | term <- S.toAscList (S.fromList [tagged multi pos tm | (pos, k) <- zip [0 ..] (ixKeys ix), tm <- valueTerms (vals !! ikColumn k)])
              ]
  | all (isNothing . ikExpr) (ixKeys ix) && isNothing (ixPredicate ix) =
      pure $ \vals storage -> build (map ((vals !!) . ikColumn) (ixKeys ix)) storage
  | otherwise = do
      frame <- newFrame
      r <- newResolver [] (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just m)
      keys <- forM (ixKeys ix) $ \k -> resolve r (keySyntax k) (Just (ikType k))
      pred' <- forM (ixPredicate ix) (writtenPredicate r . snd)
      pure $ \vals storage -> unmetered m $ do
        setFrame frame vals
        ok <- case pred' of
          Nothing -> pure True
          Just p -> do
            v <- exRun p m
            pure (not (isNull v) && boolOf v)
        if not ok
          then pure []
          else do
            vs <- mapM (\e -> exRun e m) keys
            build vs storage
  where
    m = qcMeter ctx
    keySyntax k = maybe (ColName [colName (tblColumns t !! ikColumn k)]) snd (ikExpr k)
    -- a collated column key stores its sort key (encoding.md §2.12)
    keyColl k v = if ikColumn k >= 0 then collateKey (colCollation (tblColumns t !! ikColumn k)) v else Right v
    build vs storage = do
      slots <- forM (zip vs (ixKeys ix)) $ \(v, k) -> either throwIO pure (keyColl k v >>= \v' -> encodeOrderedSlot v' (ikDesc k) (ikNullsFirst k))
      let prefix = B.concat slots
      pure [IxEntry (prefix `B.append` storage) (if ixUnique ix && not (any isNull vs) then Just prefix else Nothing) (B.length storage)]

indexKeyFns :: QCtx -> Table -> IO [IxKeyFn]
indexKeyFns ctx t = mapM (indexKeyFn ctx t) (tblIndexes t)

-- | The first byte string greater than every string with this prefix.
prefixAfter :: B.ByteString -> Maybe B.ByteString
prefixAfter p = case B.findIndexEnd (/= 255) p of
  Nothing -> Nothing
  Just i -> Just (B.snoc (B.take i p) (B.index p i + 1))

indexPut :: Index -> IxEntry -> IO Index
indexPut ix e = do
  forM_ (ieUnique e) $ \prefix -> do
    let clash = treeRange (ixTree ix) (Just (prefix, True)) (fmap (\u -> (u, False)) (prefixAfter prefix))
    unless (null clash) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ ixName ix ++ "\""))
  tree' <- either throwIO pure (entryPut ix (ixTree ix) e)
  pure ix {ixTree = tree'}

-- | Physical entry edits: an ordered index stores each entry as its own record; a GIN entry
-- term ‖ storage key joins its term's posting runs (gin.md §4.5).
entryPut :: Index -> Tree -> IxEntry -> Either SqlError Tree
entryPut ix tr e
  | ixKind ix == 1 = let (term, sk) = B.splitAt (B.length (ieKey e) - ieSkey e) (ieKey e) in ginInsert tr term sk
  | otherwise = treePut tr (Entry (ieKey e) (Row []))

entryDel :: Index -> Tree -> IxEntry -> Either SqlError Tree
entryDel ix tr e
  | ixKind ix == 1 = let (term, sk) = B.splitAt (B.length (ieKey e) - ieSkey e) (ieKey e) in ginRemove tr term sk
  | otherwise = treeRemove tr (ieKey e)

-- | Build an index from its complete entry list: ordered entries inserted in key order, GIN
-- postings packed greedily into runs.
indexBuild :: Index -> [IxEntry] -> IO Index
indexBuild ix0 entries
  | ixKind ix0 == 1 = do
      tr <- either throwIO pure (ginBuild (ixTree ix0) [B.splitAt (B.length (ieKey e) - ieSkey e) (ieKey e) | e <- entries])
      pure ix0 {ixTree = tr}
  | otherwise = foldM indexPut ix0 (sortOn ieKey entries) >>= finishIndexGist

indexInsert :: IxKeyFn -> Index -> [Value] -> B.ByteString -> IO Index
indexInsert fn ix vals storage = fn vals storage >>= foldM indexPut ix

createIndex :: QCtx -> Snapshot -> Statement -> IO Snapshot
createIndex ctx snap st = do
  let tname = last (ciTable st)
      gin = ciMethod st == "gin"
      gist = ciMethod st == "gist"
  when (M.member tname (snViews snap) && not (isMatview snap tname)) $ throwIO (sqlError "42809" ("\"" ++ tname ++ "\" is not a table"))
  t <- tableOf snap (ciTable st)
  case ciMethod st of
    "btree" -> pure ()
    "gist" -> do
      when (ciUnique st) $ throwIO (featureNotSupported "access method gist does not support unique indexes")
    "gin" -> pure ()
    other -> throwIO (sqlError "42704" ("access method \"" ++ other ++ "\" does not exist"))
  virtualIndexGuard t (map ikdExpr (ciKeys st) ++ maybe [] pure (ciWhere st))
  let m = qcMeter ctx
  frame <- newFrame
  r <- newResolver [] (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just m)
  (keys, parts) <-
    foldM
      ( \(ks, ps) kd -> do
          let syntax = unwrap (ikdExpr kd)
          (col, e) <- case syntax of
            ColName [n] -> do
              e <- resolve r syntax Nothing
              pure (fromMaybe (-1) (tableColumnIndex t n), e)
            ColName _ -> throwIO (syntaxError "qualified index column")
            _ -> do
              validateIndexExpression syntax
              noWholeRow t syntax
              e <- resolve r syntax Nothing
              immutableCheck r "expression" syntax
              pure (-1, e)
          -- an opclass name is accepted only as the key's default: a host type's GiST opclass
          -- (host-types.md §7.3); any other is 42704
          forM_ (ikdOpclass kd) $ \oc ->
            unless (gist && maybe False ((== oc) . grName) (hostInfo (exType e) >>= hiGist)) $
              throwIO (sqlError "42704" ("operator class \"" ++ oc ++ "\" does not exist for access method \"" ++ ciMethod st ++ "\""))
          if gin
            then do
              when (ikdDesc kd || ikdExplicitDirection kd) $ throwIO (featureNotSupported "access method \"gin\" does not support ASC/DESC options")
              when (isJust (ikdNullsFirst kd)) $ throwIO (featureNotSupported "access method \"gin\" does not support NULLS FIRST/LAST options")
              when (col < 0) $ throwIO (featureNotSupported "an expression key is not supported for a GIN index")
              ginOpclass (exType e)
            else if gist
            then do
              gistOpclass (exType e)
              when (ikdDesc kd || ikdExplicitDirection kd) $ throwIO (featureNotSupported "access method \"gist\" does not support ASC/DESC options")
              when (isJust (ikdNullsFirst kd)) $ throwIO (featureNotSupported "access method \"gist\" does not support NULLS FIRST/LAST options")
            else unless (indexable (exType e)) $ throwIO (featureNotSupported ("type " ++ typeName (exType e) ++ " is not indexable"))
          let storedExpr = case ikdExpr kd of
                Stored txt ex -> Just (txt, ex)
                ex -> Just ("", ex)
              key = IndexKey col (if col >= 0 then Nothing else storedExpr) (exType e) (ikdDesc kd) (fromMaybe (ikdDesc kd) (ikdNullsFirst kd)) "C"
              part = if col >= 0 then colName (tblColumns t !! col) else case syntax of
                Call f -> fName f
                _ -> "expr"
              cand = head [c | i <- [0 :: Int ..], let c = if i == 0 then part else part ++ show i, c `notElem` ps]
          pure (ks ++ [key], ps ++ [cand])
      )
      ([], [])
      (ciKeys st)
  when gin $ when (ciUnique st) $ throwIO (featureNotSupported "access method gin does not support unique indexes")
  -- GIN and GiST take up to 32 key columns (gin.md §4.4, gist.md §5.2)
  when ((gin || gist) && length keys > 32) $ throwIO (sqlError "54011" "cannot use more than 32 columns in an index")
  predicate <- forM (ciWhere st) $ \w -> do
    validateIndexExpression (unwrap w)
    noWholeRow t (unwrap w)
    e <- resolve r w (Just tBool)
    when (exType e /= tBool) $ throwIO (typeMismatch "index predicate must be boolean")
    immutableCheck r "predicate" (unwrap w)
    pure (case w of Stored txt ex -> (txt, ex); ex -> ("", ex))
  name <- case ciName st of
    Nothing -> pure (autoNameJoined snap tname (foldr1 (\a b -> a ++ "_" ++ b) parts) "idx")
    Just qn -> do
      when (take 4 (last qn) == "jed_") $ throwIO (sqlError "42939" ("index name \"" ++ last qn ++ "\" is reserved"))
      pure (last qn)
  if relationTaken snap name
    then if ciIfNotExists st then pure snap else throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
    else do
      let ix0 = Index name keys (ciUnique st) False predicate (if gin then 1 else if gist then 2 else 0) (emptyTree pageSizeDefault indexCodec) [] Nothing Nothing []
      fn <- indexKeyFn ctx t ix0
      chargeN m (fromIntegral (scanPageCount (tblRows t)) * costPageRead)
      guard m
      entries <- fmap concat . forM (treeEntries (tblRows t)) $ \e -> do
        chargeN m costStorageRowRead
        guard m
        vals <- tableRowValues t e
        fn vals (eKey e)
      ix <- indexBuild ix0 entries
      pure (putTable (stageBuiltIndex (qcMeter ctx) ix t {tblIndexes = sortOn (encode . ixName) (tblIndexes t ++ [ix])}) snap)

-- | A GiST key column's operator class (gist.md §5/§6): range_ops, or scalar `=` over a fixed-width
-- keyable; the variable-width keyables are deferred (0A000), anything else has none (42704).
gistOpclass :: SqlType -> IO ()
gistOpclass t
  | tKind t == KRange = pure ()
  | Just _ <- hostInfo t >>= hiGist = pure ()
  -- a fixed-width host class takes the scalar `=` opclass (host-types.md §4)
  | Just c <- hostUseClass t, c /= HcVarbytes = pure ()
  | tKind t `elem` [KI16, KI32, KI64, KBool, KUuid, KDate, KTimestamp, KTimestamptz, KTime, KF32, KF64, KInterval] = pure ()
  | tKind t `elem` [KText, KBytea, KDecimal] = throwIO (featureNotSupported ("a gist index on type " ++ typeName t ++ " is not supported yet"))
  | otherwise = throwIO (sqlError "42704" ("data type " ++ typeName t ++ " has no default operator class for access method \"gist\""))

-- | A GIN key column's operator class (gin.md §3 step 3): jsonb_ops, or array_ops over an admitted
-- scalar element type.
ginOpclass :: SqlType -> IO ()
ginOpclass t
  | tKind t == KJsonb = pure ()
  | tKind t == KArray = case tElement t of
      Just et | tKind et `elem` [KI16, KI32, KI64, KBool, KUuid, KDate, KTimestamp, KTimestamptz, KTime, KF32, KF64, KInterval, KText, KBpchar, KBytea, KDecimal, KEnum, KJsonb] -> pure ()
      Just et | incomparable et -> throwIO (undefinedFunction ("could not identify an equality operator for type " ++ typeName et))
      -- a comparable host element: its terms are its key images (host-types.md §4)
      Just et | tKind et == KHost -> pure ()
      -- a composite element whose every field is a key type (gin.md §4.6)
      Just et | tKind et == KComposite && all (keyField . fieldType) (tFields et) -> pure ()
      _ -> throwIO (featureNotSupported ("GIN index on " ++ typeName t ++ " is not supported"))
  | otherwise = throwIO (sqlError "42704" ("data type " ++ typeName t ++ " has no default operator class for access method gin"))
  where
    keyField ft = tKind ft `notElem` [KJson, KJsonb, KJsonpath, KRecord, KUnknown] && not (tKind ft == KArray && maybe False ((== KComposite) . tKind) (tElement ft)) && (tKind ft /= KComposite || all (keyField . fieldType) (tFields ft))

-- | Index expressions and predicates admit no subqueries, aggregates or window functions.
-- | The admission contract of index-dependencies.md: session, clock, entropy and state
-- dependencies are 42P17 anywhere in the expression (compositional, not a prover).
immutableCheck :: Resolver -> String -> Expr -> IO ()
immutableCheck r what e0 = go e0
  where
    reject = throwIO (sqlError "42P17" ("functions in index " ++ what ++ " must be marked IMMUTABLE"))
    typeOf x = exType <$> resolve r x Nothing
    isTz t = tKind t == KTimestamptz || maybe False isTz (tElement t) || any (isTz . fieldType) (tFields t)
    clockWord t = map toLowerA (trimA t) `elem` ["now", "today", "tomorrow", "yesterday"]
    toLowerA c = if c >= 'A' && c <= 'Z' then toEnum (fromEnum c + 32) else c
    trimA = reverse . dropWhile (== ' ') . reverse . dropWhile (== ' ')
    hasOffset t = any (`elem` ("+-" :: String)) (drop 10 t) || 'Z' `elem` t || map toLowerA (trimA t) `elem` ["infinity", "-infinity"]
    go ex = do
      -- a bare clock-relative literal beside a date operand reads as a date special (date.md §6)
      case ex of
        Binary _ a b -> forM_ [(a, b), (b, a)] $ \(lit, other) -> case unwrap lit of
          Lit LString txt | clockWord txt -> do
            t <- typeOf other
            when (tKind t == KDate) reject
          _ -> pure ()
        _ -> pure ()
      case ex of
        Call f
          | fName f `elem` ["concat", "concat_ws", "format", "now", "clock_timestamp", "current_date", "current_timestamp", "localtimestamp", "localtime", "transaction_timestamp", "statement_timestamp", "uuidv4", "gen_random_uuid", "uuidv7", "random", "nextval", "setval", "currval", "lastval", "current_setting", "jsonb_path_exists_tz", "jsonb_path_match_tz", "jsonb_path_query_tz", "jsonb_path_query_array_tz", "jsonb_path_query_first_tz"] -> reject
          | fName f == "age" -> do
              ts <- mapM typeOf (fArgs f)
              when (length ts == 1 || any isTz ts) reject
          | fName f == "date_trunc" && length (fArgs f) == 2 -> do
              t <- typeOf (fArgs f !! 1)
              when (isTz t) reject
          | fName f == "make_timestamptz" && length (fArgs f) == 6 -> reject
          | fName f `elem` ["extract", "date_part"] && length (fArgs f) == 2 -> do
              t <- typeOf (fArgs f !! 1)
              let field = case unwrap (head (fArgs f)) of
                    Lit LString x -> Just (map toLowerA x)
                    _ -> Nothing
              when (isTz t && field /= Just "epoch") reject
          | fName f `elem` ["to_json", "to_jsonb", "array_to_json", "row_to_json", "json_scalar", "json_build_array", "jsonb_build_array", "json_build_object", "jsonb_build_object", "to_char"] -> do
              ts <- mapM typeOf (fArgs f)
              when (any isTz ts) reject
        JsonSql j | jsKind j == "json_scalar" -> do
          t <- typeOf (jsContext j)
          when (isTz t) reject
        Cast v tn -> do
          target <- typeOf ex
          case unwrap v of
            Lit LString txt
              | tKind target == KDate && clockWord txt -> reject
              | tKind target == KTimestamptz && not (hasOffset txt) -> reject
              | otherwise -> pure ()
            _ -> do
              from <- typeOf v
              let crosses = (tKind from == KTimestamptz) /= (tKind target == KTimestamptz) && all (`elem` [KDate, KTimestamp, KTimestamptz, KTime, KText]) [tKind from, tKind target]
              -- text → enum goes through enum_in, which is stable (enum.md)
              when (tKind from == KText && tKind target `elem` [KDate, KTimestamp, KTimestamptz, KTime, KInterval, KEnum]) reject
              when (crosses && tKind from /= KText) reject
              when (isTz from && tKind target == KText) reject
          let _ = tn
          pure ()
        Binary "||" a b -> do
          ta <- typeOf a
          tb <- typeOf b
          when (any isTz [ta, tb] && not (tKind ta == KArray || tKind tb == KArray)) reject
        Binary op a b | op `elem` ["+", "-"] -> do
          ta <- typeOf a
          tb <- typeOf b
          let tzSide = tKind ta == KTimestamptz || tKind tb == KTimestamptz
              ivSide = tKind ta == KInterval || tKind tb == KInterval
          when (tzSide && ivSide) $ do
            let ivExpr = if tKind ta == KInterval then a else b
            ive <- resolve r ivExpr Nothing
            case exFolded ive of
              Just v | DInterval iv <- vDatum v, ivMonths iv == 0 && ivDays iv == 0 -> pure ()
              _ -> reject
        _ -> pure ()
      mapM_ go (children ex)

-- Attached databases (attached-databases.md) ------------------------------------------------------

-- | A RETURNING list's column collations (collation.md §1): a target column keeps its own, a
-- COLLATE its explicit one; anything else none. Falls back to none when the shape is unclear.
returningColls :: Snapshot -> Statement -> Int -> [Coll]
returningColls snap st n =
  let (qn, ret) = case st of
        SInsert {} -> (insTable st, insReturning st)
        SUpdate {} -> (updTable st, updReturning st)
        SDelete {} -> (delTable st, delReturning st)
        SMerge {} -> (mrgTable st, mrgReturning st)
        _ -> ([], Nothing)
      key = maybe (last qn) (`attachKey` last qn) (attachedOf snap qn)
      cols = maybe [] tblColumns (if null qn then Nothing else lookupTable snap key)
      colColl c = if collatable (colType c) then collImplicit (Just (colCollation c)) else collNone
      itemColls it = case itemExpr it of
        Star _ -> map colColl cols
        ColName ps -> [maybe collNone colColl (lookup (last ps) [(colName c, c) | c <- cols])]
        Collate _ c -> [collImplicit (Just c)]
        _ -> [collNone]
      out = maybe [] (concatMap itemColls . retItems) ret
   in if length out == n then out else replicate n collNone

-- | Why a view cannot be planned: it, or a view it reads, did not parse.
viewUnparsed :: Snapshot -> View -> Maybe String
viewUnparsed snap = go []
  where
    go seen v = case viewQuery v of
      SUnparsed d -> Just d
      _ -> case [d | (1, n) <- viewDeps v, n `notElem` seen, Just w <- [M.lookup n (snViews snap)], Just d <- [go (n : seen) w]] of
        (d : _) -> Just d
        [] -> Nothing

-- | The attached database a qualified name names; an unknown qualifier is 42P01.
attachedOf :: Snapshot -> QName -> Maybe Name
attachedOf snap qn = case qn of
  [db, _] | db `notElem` ["main", "temp"], db `elem` snAttached snap -> Just db
  _ -> Nothing

-- | A name as its own database sees it.
scopeName :: Snapshot -> QName -> QName
scopeName snap qn = maybe qn (const [last qn]) (attachedOf snap qn)

-- | Run a single-database action: on the projected attachment, or on the implicit databases.
inScope :: Snapshot -> QName -> (Snapshot -> QName -> IO Snapshot) -> IO Snapshot
inScope snap qn act = case qn of
  [db, _] | db `notElem` ["main", "temp"], db `notElem` snAttached snap -> throwIO (undefinedTable ("database \"" ++ db ++ "\" is not attached"))
  _ -> case attachedOf snap qn of
    Just db -> do
      sub <- act (projectDb db snap) [last qn]
      pure (injectDb db sub snap)
    Nothing -> do
      let attachedTables = M.filterWithKey (\k _ -> isAttachedKey k) (snTables snap)
      sub <- act snap {snTables = implicitTables snap} qn
      pure sub {snTables = M.union (snTables sub) attachedTables}

-- | The v1 narrowings of a table in an attached database (attached-databases.md §11): 0A000.
attachmentTableNarrowings :: Snapshot -> Statement -> IO ()
attachmentTableNarrowings snap st = do
  let no what = throwIO (featureNotSupported (what ++ " is not supported on an attached database's table"))
      defs = ctColumns st
      cons = ctConstraints st ++ concatMap cdConstraints defs
  forM_ defs $ \d -> do
    when (tnName (cdType d) `elem` ["serial", "bigserial", "smallserial", "serial2", "serial4", "serial8"]) $ no "a serial column"
    when (isJust (cdIdentity d)) $ no "an identity column"
    when (isJust (cdCollation d)) $ no "COLLATE"
    when (M.member (tnName (cdType d)) (snTypes snap)) $ no "a composite-typed column"
  forM_ cons $ \c -> do
    when (conKind c == "foreign_key") $ no "FOREIGN KEY"
    when (conKind c == "exclude") $ no "EXCLUDE"

-- Temporary tables (temp-tables.md) ----------------------------------------------------------------

-- | A qualified name must name its database's object: temp.x a temp relation, main.x a persistent
-- one, any other qualifier an attached database (none here): 42P01.
checkQualifier :: Snapshot -> QName -> IO ()
checkQualifier snap qn = case qn of
  [q, n]
    | q `notElem` ["main", "temp"] -> throwIO (undefinedTable ("database \"" ++ q ++ "\" is not attached"))
    | otherwise ->
        let temp = case (M.lookup n (snTables snap), M.lookup n (snViews snap)) of
              (Just t, _) -> Just (tblTemp t)
              (_, Just v) -> Just (viewFlags v .&. 4 /= 0)
              _ -> Nothing
         in case temp of
              Just isT | isT /= (q == "temp") -> throwIO (undefinedTable ("relation \"" ++ q ++ "." ++ n ++ "\" does not exist"))
              _ -> pure ()
  _ -> pure ()

-- | Whether CREATE makes a temporary table: TEMP, or a temp.-qualified name; a TEMP table under the
-- main qualifier (or another database) is 42601.
createsTemp :: Statement -> IO Bool
createsTemp st = case ctName st of
  [q, _] | q == "temp" -> pure True
  [q, _] | ctTemp st -> throwIO (syntaxError ("cannot create temporary relation in non-temporary schema \"" ++ q ++ "\""))
  _ -> pure (ctTemp st)

onCommitCode :: Statement -> Int
onCommitCode st = case ctOnCommit st of
  Just "delete" -> 1
  Just "drop" -> 2
  _ -> 0

-- | The ON COMMIT actions at a read-write commit (§5.1): the FK check, truncations, then drops.
applyOnCommit :: Snapshot -> IO Snapshot
applyOnCommit snap = do
  let tables = M.elems (snTables snap)
      deleteSet = sortOn encode [tblName t | t <- tables, tblOnCommit t == 1]
      dropSet = sortOn encode [tblName t | t <- tables, tblOnCommit t == 2]
  forM_ deleteSet $ \p ->
    case sortOn encode [tblName c | c <- tables, tblName c `notElem` deleteSet, any ((== p) . fkParent) (tblForeignKeys c)] of
      (_ : _) -> throwIO (featureNotSupported "unsupported ON COMMIT and foreign key combination")
      [] -> pure ()
  let truncate' t =
        let rowsGone = treeSize (tblRows t) > 0
         in t
              { tblRows = (tblRows t) {tRoot = Nothing, tCount = 0}
              , tblIndexes = [ix {ixTree = (ixTree ix) {tRoot = Nothing, tCount = 0}, ixGistTree = Nothing, ixGistImage = Nothing} | ix <- tblIndexes t]
              , tblStats = if rowsGone then M.map (\f -> f {csStale = True}) (tblStats t) else tblStats t
              }
      snapT = snap {snTables = M.map (\t -> if tblName t `elem` deleteSet then truncate' t else t) (snTables snap)}
  if null dropSet then pure snapT else dropTables snapT [[n] | n <- dropSet] False True

-- ANALYZE (statistics.md) ---------------------------------------------------------------------------

-- | `ANALYZE t [(cols)]`: collect each requested column's facts in order and replace them (§1, §4).
analyzeTable :: QCtx -> Snapshot -> QName -> [Name] -> IO Snapshot
analyzeTable ctx snap qn cols = do
  let name = last qn
  when (length qn > 1 && head qn `notElem` ["main", "temp"]) $ throwIO (undefinedTable ("database \"" ++ head qn ++ "\" is not attached"))
  when (name `elem` catalogNames) $ throwIO (sqlError "42809" ("cannot modify system relation \"" ++ name ++ "\""))
  case lookupTable snap name of
    Nothing
      | M.member name (snViews snap) -> pure snap
      | otherwise -> throwIO (undefinedTable ("relation \"" ++ name ++ "\" does not exist"))
    Just t -> do
      forM_ (zip [0 :: Int ..] cols) $ \(i, c) -> when (c `elem` take i cols) $ throwIO (sqlError "42701" ("column \"" ++ c ++ "\" of relation \"" ++ name ++ "\" appears more than once"))
      ords <-
        if null cols
          then pure [0 .. length (tblColumns t) - 1]
          else forM cols $ \c -> maybe (throwIO (undefinedColumn ("column \"" ++ c ++ "\" of relation \"" ++ name ++ "\" does not exist"))) pure (tableColumnIndex t c)
      facts <- forM ords $ \o -> (,) o <$> collectColumn (qcMeter ctx) (tableRowValues t) t o
      pure (putTable t {tblStats = M.union (M.fromList facts) (tblStats t)} snap)

-- | A DML statement marks the facts of every table whose rows it changed stale (§2).
markStale :: Snapshot -> Snapshot -> IO Snapshot
markStale before after = do
  tables <- forM (M.toList (snTables after)) $ \(n, t) ->
    if M.null (tblStats t) || all csStale (M.elems (tblStats t))
      then pure (n, t)
      else case M.lookup n (snTables before) of
        Just t0 -> do
          same <- sameRows (tblRows t0) (tblRows t)
          pure (n, if same then t else t {tblStats = M.map (\f -> f {csStale = True}) (tblStats t)})
        Nothing -> pure (n, t)
  pure after {snTables = M.fromList tables}
  where
    sameRows a b
      | treeSize a /= treeSize b = pure False
      | otherwise = do
          ra <- evaluate (tRoot a)
          rb <- evaluate (tRoot b)
          na <- makeStableName ra
          nb <- makeStableName rb
          pure (na == nb)

-- Generated columns (generated-columns.md) ---------------------------------------------------------

-- | Admit each column's GENERATED ALWAYS AS (expr) STORED clause (§1, §2): STORED only, no DEFAULT,
-- the structural pre-walk, no reference to a generated column, immutable, assignable to the column.
generatedColumns :: QCtx -> Name -> [ColumnDef] -> [Column] -> IO [Column]
generatedColumns ctx tname defs cols = do
  let genNames = [cdName d | d <- defs, isJust (cdGenerated d)]
  -- every virtual column's type is checked before any generation expression (§2.4)
  forM_ (zip defs cols) $ \(d, c) -> case cdGenerated d of
    Just g | genStored g /= Just True -> virtualTypeCheck (colName c) (colType c)
    _ -> pure ()
  forM (zip defs cols) (generatedColumn ctx tname genNames cols)

-- | Nothing that persists a value derived from a virtual column (generated-columns.md §2.2): a key,
-- a unique / exclusion constraint, or a foreign key's referencing column. A foreign key's writing
-- action is §2.5's 42601 first.
virtualConstraintGuard :: [Column] -> Constraint -> IO ()
virtualConstraintGuard cols c = do
  let virtualNames = [colName col | col <- cols, colVirtual col]
      hits ns = any (`elem` virtualNames) ns
      exprNames = concatMap (columnNamesIn . fst) (conExclude c) ++ maybe [] columnNamesIn (conExpr c)
  case conKind c of
    "primary_key" | hits (conColumns c) -> throwIO (featureNotSupported "primary keys on virtual generated columns are not supported")
    "unique" | hits (conColumns c) -> throwIO (featureNotSupported "unique constraints on virtual generated columns are not supported")
    "exclude" | hits (conColumns c ++ exprNames) -> throwIO (featureNotSupported "unique constraints on virtual generated columns are not supported")
    "foreign_key" | hits (conColumns c) -> do
      when (conOnUpdate c `elem` ["cascade", "set_null", "set_default"]) $ throwIO (syntaxError "invalid ON UPDATE action for foreign key constraint containing generated column")
      when (conOnDelete c `elem` ["set_null", "set_default"]) $ throwIO (syntaxError "invalid ON DELETE action for foreign key constraint containing generated column")
      throwIO (featureNotSupported "foreign key constraints on virtual generated columns are not supported")
    _ -> pure ()

-- | An index may not read a virtual column: a key column, an expression's column, or a predicate's (§2.2).
virtualIndexGuard :: Table -> [Expr] -> IO ()
virtualIndexGuard t es =
  when (any (`elem` [colName c | c <- tblColumns t, colVirtual c]) (concatMap columnNamesIn es)) $
    throwIO (featureNotSupported "indexes on virtual generated columns are not supported")

-- | A virtual column's value over a row: its expansion evaluated (generated-columns.md §4.1).
virtualEval :: QCtx -> Table -> IO (Int -> [Value] -> IO Value)
virtualEval ctx t = do
  frame <- newFrame
  r <- newResolver [] (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  pure $ \i vals -> do
    setFrame frame vals
    e <- resolve r (ColName ["$slot", show i]) Nothing
    exRun e (qcMeter ctx)

-- | A virtual column may not have a user-defined type (generated-columns.md §2.1): a composite
-- recurses into its fields (naming each), an array into its element, a range into its subtype.
virtualTypeCheck :: Name -> SqlType -> IO ()
virtualTypeCheck n t = do
  when (isJust (tDomain t)) $ throwIO (featureNotSupported ("virtual generated column \"" ++ n ++ "\" cannot have a domain type"))
  case tKind t of
    KComposite -> mapM_ (\f -> virtualTypeCheck (fieldName f) (fieldType f)) (tFields t)
    KArray -> mapM_ (virtualTypeCheck n) (tElement t)
    KRange -> mapM_ (virtualTypeCheck n) (tElement t)
    _ -> pure ()
  when (userDefinedType t) $ throwIO (featureNotSupported ("virtual generated column \"" ++ n ++ "\" cannot have a user-defined type"))

-- | A composite type (a user-defined type, §2.1).
userDefinedType :: SqlType -> Bool
userDefinedType t = tKind t `elem` [KComposite, KEnum]

-- | A type is or contains a user-defined type (§2.3 step 5's walk).
usesUserDefinedType :: SqlType -> Bool
usesUserDefinedType t = userDefinedType t || isJust (tDomain t) || maybe False usesUserDefinedType (tElement t) || any (usesUserDefinedType . fieldType) (tFields t)

generatedColumn :: QCtx -> Name -> [Name] -> [Column] -> (ColumnDef, Column) -> IO Column
generatedColumn ctx tname genNames cols (d, c) = case cdGenerated d of
    Nothing -> pure c
    Just g -> do
      let virtual = genStored g /= Just True
      when (any ((== "default") . conKind) (cdConstraints d)) $
        throwIO (syntaxError ("both default and generation expression specified for column \"" ++ cdName d ++ "\" of table \"" ++ tname ++ "\""))
      let (txt, ex) = case genExpr g of
            Stored t e -> (t, e)
            e -> ("", e)
      generationWalk ex
      forM_ (columnNamesIn ex) $ \n -> when (n `elem` genNames) $
        throwIO (sqlError "42P17" ("cannot use generated column \"" ++ n ++ "\" in column generation expression"))
      let prov = Table tname cols [] [] (emptyTree pageSizeDefault indexCodec) 0 [] [] [] M.empty False 0 0 M.empty
      frame <- newFrame
      r <- newResolver [] (tableBindings prov Nothing) frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
      _ <- resolveAssignment r ex (colType c) `catch` \(e :: SqlError) ->
        if errCode e == "42804"
          then do
            et <- exType <$> resolve r ex Nothing
            throwIO (sqlError "42804" ("column \"" ++ cdName d ++ "\" is of type " ++ typeName (colType c) ++ " but default expression is of type " ++ typeName et))
          else throwIO e
      immutableCheck r "expression" ex `catch` \(e :: SqlError) ->
        if errCode e == "42P17" then throwIO (sqlError "42P17" "generation expression is not immutable") else throwIO e
      -- a host function: virtual is PostgreSQL's user-defined-function rule, stored a follow-on (§2.3 steps 5, 6)
      hosts <- readIORef (rHostCalls r)
      when (hosts > 0) $ throwIO (featureNotSupported (if virtual then "generation expression uses user-defined function" else "a host function in a column generation expression is not supported yet"))
      -- a virtual expression may not use a user-defined type (§2.3 step 5)
      let castsUserType = any (\k -> exprNamesType k ex) (M.keys (snTypes (qcSnapshot ctx)))
      when (virtual && (castsUserType || any (\n -> maybe False (usesUserDefinedType . colType) (lookupCol n)) (columnNamesIn ex))) $
        throwIO (featureNotSupported "generation expression uses user-defined type")
      pure c {colGenerated = Just (txt, ex), colVirtual = virtual}
  where
    lookupCol n = case [cc | cc <- cols, colName cc == n] of
      (cc : _) -> Just cc
      [] -> Nothing

-- | The generation expression's structural pre-walk (§2 step 1).
generationWalk :: Expr -> IO ()
generationWalk e = do
  case e of
    Subquery _ -> throwIO (featureNotSupported "cannot use subquery in column generation expression")
    Exists _ -> throwIO (featureNotSupported "cannot use subquery in column generation expression")
    In _ _ (Just _) _ -> throwIO (featureNotSupported "cannot use subquery in column generation expression")
    WindowCall {} -> throwIO (sqlError "42P20" "window functions are not allowed in column generation expressions")
    Param i -> throwIO (sqlError "42P02" ("there is no parameter $" ++ show i))
    Call f | fName f `elem` aggregateNames -> throwIO (sqlError "42803" "aggregate functions are not allowed in column generation expressions")
    -- a timezone-data dependency (a named zone or a nonconstant zone) is a follow-on (§2)
    Call f | fName f == "timezone", (z : _) <- fArgs f, not (fixedZone (unwrap z)) ->
      throwIO (featureNotSupported "a generation expression that depends on time zone data is not supported yet")
    Call f | fName f `elem` ["generate_series", "unnest", "jsonb_array_elements", "json_array_elements", "regexp_matches", "jsonb_each", "json_each", "jsonb_object_keys", "json_object_keys"] ->
      throwIO (featureNotSupported "set-returning functions are not allowed in column generation expressions")
    _ -> pure ()
  mapM_ generationWalk (children e)

-- | A zone argument with no timezone-data dependency: 'UTC' or a fixed offset literal.
fixedZone :: Expr -> Bool
fixedZone z = case z of
  Lit LString t -> map toUpperA t `elem` ["UTC", "Z", "GMT", "ZULU"] || startsOffset t || take 1 t `elem` ["+", "-"]
  Cast x _ -> fixedZone (unwrap x)
  _ -> False
  where
    toUpperA ch = if ch >= 'a' && ch <= 'z' then toEnum (fromEnum ch - 32) else ch
    startsOffset t = take 3 (map toUpperA t) `elem` ["UTC"] && length t > 3

-- | The bare column names an expression references.
columnNamesIn :: Expr -> [Name]
columnNamesIn e = case e of
  Stored _ x -> columnNamesIn x
  ColName ns -> [last ns]
  Subquery _ -> []
  Exists _ -> []
  _ -> concatMap columnNamesIn (children e)

-- | The row's generated columns, recomputed in column order (§3.1 step 2): all of them, or with
-- `Just targets` only those whose expression references a target column (§3.2).
prepareGenerated :: QCtx -> Table -> IO (Maybe [Int] -> [Value] -> IO [Value])
prepareGenerated ctx t
  | not (any (isJust . colGenerated) (tblColumns t)) = pure (\_ vals -> pure vals)
  | otherwise = do
      frame <- newFrame
      r <- newResolver [] (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
      gens <- forM [(i, c, ex) | (i, c) <- zip [0 :: Int ..] (tblColumns t), not (colVirtual c), Just (_, ex) <- [colGenerated c]] $ \(i, c, ex) -> do
        e <- resolveAssignment r ex (colType c)
        let refs = [j | n <- columnNamesIn ex, Just j <- [tableColumnIndex t n]]
        pure (i, c, e, refs)
      let m = qcMeter ctx
      pure $ \targets vals ->
        foldM
          ( \vs (i, c, e, refs) ->
              if maybe True (any (`elem` refs)) targets
                then do
                  setFrame frame vs
                  v <- exRun e m
                  v' <- castValue (Just m) v (colType c)
                  pure [if j == i then v' else x | (j, x) <- zip [0 ..] vs]
                else pure vs
          )
          vals
          gens

-- | INSERT may give a generated column only DEFAULT (§3.1): 428C9.
generatedInsertCheck :: Table -> Statement -> [Int] -> [(Int, Expr)] -> IO ()
generatedInsertCheck t st targets viewDefs =
  forM_ [(i, c) | (i, c) <- zip [0 :: Int ..] (tblColumns t), isJust (colGenerated c)] $ \(i, c) -> do
    let pos = lookup i (zip targets [0 :: Int ..])
        supplied = case pos of
          Nothing -> False
          Just k -> isJust (insQuery st) || any (\row -> case drop k row of
            (x : _) -> unwrap x /= Default
            [] -> False) (insRows st)
        viaView = isJust (lookup i viewDefs) && (isNothing pos || not supplied)
    when (supplied || viaView) $ throwIO (sqlError "428C9" ("cannot insert a non-DEFAULT value into column \"" ++ colName c ++ "\""))

-- | A persisted index expression or predicate may not hold a whole-row reference (its
-- dependencies are the columns it names; ADD COLUMN would change the value): 0A000.
noWholeRow :: Table -> Expr -> IO ()
noWholeRow t e = case unwrap e of
  ColName [n] | n == tblName t, isNothing (tableColumnIndex t n) -> throwIO (featureNotSupported "index expressions and predicates cannot contain whole-row variables")
  x -> mapM_ (noWholeRow t) (children x)

validateIndexExpression :: Expr -> IO ()
validateIndexExpression e = do
  case e of
    Subquery _ -> throwIO (featureNotSupported "cannot use subquery in index expression")
    Exists _ -> throwIO (featureNotSupported "cannot use subquery in index expression")
    In _ _ (Just _) _ -> throwIO (featureNotSupported "cannot use subquery in index expression")
    WindowCall {} -> throwIO (sqlError "42P20" "window functions are not allowed in index expressions")
    Param _ -> throwIO (sqlError "42P02" "there is no parameter in index expression")
    Call f | fName f `elem` aggregateNames -> throwIO (sqlError "42803" "aggregate functions are not allowed in index expressions")
    _ -> pure ()
  mapM_ validateIndexExpression (children e)

indexable :: SqlType -> Bool
indexable t = case tKind t of
  _ | incomparable t -> False
  KJson -> False
  KJsonpath -> False
  KUnknown -> False
  KRecord -> False
  KArray -> maybe True indexable (tElement t)
  KRange -> maybe True indexable (tElement t)
  KComposite -> all (indexable . fieldType) (tFields t)
  _ -> True

dropIndexes :: Snapshot -> [QName] -> Bool -> Bool -> IO Snapshot
dropIndexes snap0 names ifExists cascade = foldM one snap0 names
  where
    -- temp. names the session's temporary domain only; main. never reaches it (temp-tables.md)
    domainOk qn t = case qn of
      [q, _] | q == "temp" || q == "pg_temp" -> tblTemp t
             | q == "main" -> not (tblTemp t)
      _ -> True
    one snap qn = let n = last qn in case [t | t <- M.elems (snTables snap), domainOk qn t, any ((== n) . ixName) (tblIndexes t)] of
      [] | relationTaken snap n && not (any (any ((== n) . ixName) . tblIndexes) (M.elems (snTables snap))) -> throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not an index"))
         | ifExists -> pure snap
         | otherwise -> throwIO (sqlError "42704" ("index \"" ++ n ++ "\" does not exist"))
      (t : _) -> do
        when (any (\ix -> ixName ix == n && ixConstraint ix) (tblIndexes t)) $
          throwIO (sqlError "2BP01" ("cannot drop index " ++ n ++ " because constraint " ++ n ++ " on table " ++ displayName (tblName t) ++ " requires it"))
        let deps = fksOnIndex snap t n
        when (not (null deps) && not cascade) $
          throwIO (sqlError "2BP01" ("cannot drop index " ++ n ++ " because other objects depend on it"))
        let snap1 = dropForeignKeys deps snap
        t1 <- tableOf snap1 [tblName t]
        pure (putTable t1 {tblIndexes = filter ((/= n) . ixName) (tblIndexes t1)} snap1)

-- | A DELETE/UPDATE target: resolve the WHERE predicate over the table's columns, run initplans,
-- then stream the scan (page block first, one storage_row_read per row, then the filter) calling
-- the visitor for each accepted row (cost.md §3).
data Target = Target {tgFrame :: Frame, tgResolver :: Resolver, tgPred :: Maybe Expression, tgContradiction :: Bool}

targetPlan :: QCtx -> TScope -> Frame -> Resolver -> Maybe Expr -> IO Target
targetPlan ctx sc frame r wh = do
  viewWhere <- tsFilters sc frame
  pred0 <- forM wh $ \w -> do
    old <- readIORef (rFold r)
    writeIORef (rFold r) True
    e <- filterPredicate r w
    markKeyBound ctx e
    writeIORef (rFold r) old
    when (exType e /= tBool) $ throwIO (typeMismatch "argument of WHERE must be type boolean")
    pure e
  let pred' = andChain (viewWhere ++ maybe [] pure pred0)
  pure (Target frame r pred' (whereContradiction pred'))

targetScan :: QCtx -> Table -> Target -> (Entry -> [Value] -> IO ()) -> IO ()
targetScan ctx t tg visit = do
  let m = qcMeter ctx
      scanStage = fmap dpScan (qcProbes ctx)
      filterStage = fmap dpFilter (qcProbes ctx)
  atStage m filterStage (runInits ctx m)
  unless (tgContradiction tg) $ do
    -- the mutation target's costed access path (estimator.md §9.3): access work plus the WHERE per
    -- scan row, cheapest first in canonical order; its emission order is the visitation order
    preds <- resolveIndexPredicates (queryHooks ctx) t
    let cands = inventory 0 t preds True (const False) (tgPred tg)
        scored = [(estCost e, c) | (c, e) <- estimateCandidates t preds cands (tgPred tg) False]
        chosen = snd (foldl1 (\a b -> if fst b < fst a then b else a) scored)
    entries <- atStage m scanStage (runAccess m t chosen)
    forM_ entries $ \e -> do
      vals <- atStage m scanStage $ do
        chargeN m costStorageRowRead
        guard m
        tableRowValues t e
      setFrame (tgFrame tg) vals
      ok <- case tgPred tg of
        Nothing -> pure True
        Just p -> atStage m filterStage $ do
          v <- exRun p m
          pure (not (isNull v) && boolOf v)
      when ok (visit e vals)

-- | One staged index edit: the old entry to remove, the new entry to add, and its unique prefix.
data IxChange = IxChange (Maybe IxEntry) (Maybe IxEntry)

stageIndexChanges :: [IxKeyFn] -> Maybe ([Value], B.ByteString) -> Maybe ([Value], B.ByteString) -> IO [[IxChange]]
stageIndexChanges fns old new = forM fns $ \fn -> do
  o <- maybe (pure []) (\(vs, k) -> fn vs k) old
  n <- maybe (pure []) (\(vs, k) -> fn vs k) new
  let ok = map ieKey o
      nk = map ieKey n
  pure $
    if ok == nk
      then []
      else case (o, n) of
        _ | length o <= 1 && length n <= 1 -> [IxChange (safeHead o) (safeHead n)]
        _ -> [IxChange (Just x) Nothing | x <- o, ieKey x `notElem` nk] ++ [IxChange Nothing (Just y) | y <- n, ieKey y `notElem` ok]
  where
    safeHead xs = case xs of
      (x : _) -> Just x
      [] -> Nothing

-- | The statement's first fill packs the flat entries together. Subsequent
-- writes keep the R-tree shape, including inside the same transaction.
finishIndexGist :: Index -> IO Index
finishIndexGist ix
  | ixKind ix /= 2 || isJust (ixGistTree ix) || tCount (ixTree ix) == 0 = pure ix
  | otherwise = do
      let ops = map (gistOpFor . ikType) (ixKeys ix)
      leaves <- either throwIO pure (mapM (decodeGistLeaf ops . eKey) (treeEntries (ixTree ix)))
      pure ix {ixGistTree = Just (buildGist ops leaves)}

editIndexGist :: Meter -> Bool -> Index -> [IxChange] -> Tree -> IO Index
editIndexGist m paired ix changes flat = case ixGistTree ix of
  Nothing -> finishIndexGist ix {ixTree = flat}
  Just start -> do
    let ops = map (gistOpFor . ikType) (ixKeys ix)
        cap = tCapacity (ixTree ix)
        apply op tree entry = do
          leaf <- either throwIO pure (decodeGistLeaf ops (ieKey entry))
          op m cap ops tree leaf
        remove tree (IxChange old _) = maybe (pure tree) (apply removeGist tree) old
        add tree (IxChange _ new) = maybe (pure tree) (apply insertGist tree) new
        move tree change = remove tree change >>= (\next -> add next change)
    edited <- if paired
      then foldM move start changes
      else foldM remove start changes >>= (\next -> foldM add next changes)
    pure ix {ixTree = flat, ixGistTree = if tCount flat == 0 then Nothing else Just edited}

-- | Apply staged edits in the statement's canonical order (Java IndexMutation.apply): paired
-- non-unique updates edit in row order; otherwise every removal precedes every insertion, which
-- validates uniqueness as an end-state rule; a paired unique index keeps the paired physical order.
applyIndexChanges :: Meter -> Bool -> Table -> [[IxChange]] -> IO Table
applyIndexChanges m paired t perIndex = do
  ixs <- forM (zip (tblIndexes t) perIndex) $ \(ix, changes) -> do
    -- A removal must visit the original leaf before staging any edits.
    -- Containment is component-wise, including multi-column bounds.
    forM_ (ixGistImage ix) $ \(_, walk) -> do
      let ops = map (gistOpFor . ikType) (ixKeys ix)
      forM_ [e | IxChange (Just e) _ <- changes] $ \entry -> either throwIO pure $ do
        (old, _) <- decodeGistLeaf ops (ieKey entry)
        walk $ \raw -> do
          (bounds, rest) <- decodeGistLeaf ops raw
          unless (B.null rest) $ Left (corrupt "trailing GiST bound bytes")
          pure (coversGist ops bounds old)
    let tree0 = ixTree ix
        pairedTree = foldM (\tr (IxChange o n) -> do
                                tr1 <- maybe (Right tr) (entryDel ix tr) o
                                maybe (Right tr1) (entryPut ix tr1) n) tree0 changes
    if paired && not (ixUnique ix)
      then do
        tr <- either throwIO pure pairedTree
        editIndexGist m True ix changes tr
      else do
        removed <- either throwIO pure (foldM (\tr (IxChange o _) -> maybe (Right tr) (entryDel ix tr) o) tree0 changes)
        validated <- foldM (\ix' (IxChange _ n) -> maybe (pure ix') (indexPut ix') n) ix {ixTree = removed} changes
        if paired then either throwIO (\tr -> pure ix {ixTree = tr}) pairedTree else editIndexGist m False ix changes (ixTree validated)
  pure t {tblIndexes = ixs}

delete :: QCtx -> Snapshot -> Statement -> IO (ExecResult, Snapshot)
delete ctx snap st = do
  (sc, tg, ret) <- planDelete ctx snap st
  let t = tsTable sc
  run <- rootRun
  -- inside a data-modifying WITH the scan reads the pre-statement pin; the rows it matches are
  -- removed from the working state (writable-cte.md §2, last write wins §7)
  let pinT = if isJust (qcFkDefer ctx) then lookupTable (qcSnapshot ctx) (tblName t) else Nothing
      source = case pinT of
        Just pt -> \k -> targetScan ctx pt tg $ \e vals -> case treeGet (tblRows t) (eKey e) of
          Nothing -> pure ()
          Just we -> tableRowValues t we >>= \wvals -> k (we, vals) wvals
        Nothing -> \k -> targetScan ctx t tg (\e vals -> k (e, vals) vals)
  snap' <- deleteCore ctx run snap t source ret
  fkCheck ctx snap' (flushRun ctx run)
  out <- retFinish (qcMeter ctx) ret
  pure (out, snap')

planDelete :: QCtx -> Snapshot -> Statement -> IO (TScope, Target, Maybe Ret)
planDelete ctx snap st = do
  mv <- prepareViewWrite ctx {qcSnapshot = snap} (delTable st) WDelete Nothing []
  sc <- maybe (tableScope <$> tableOf snap (delTable st)) (pure . viewTScope) mv
  unless (null (delUsing st)) $ throwIO (featureNotSupported "DELETE USING is not implemented yet")
  frame <- newFrame
  r <- scopedResolver ctx sc frame (delAlias st)
  tg <- targetPlan ctx sc frame r (delWhere st)
  ret <- newReturning ctx sc (delAlias st) (delReturning st) True
  pure (sc, tg, ret)

-- | Remove every row the source visits, then run the parent-side referential closure.
-- | The source yields each row as (its working entry, the values RETURNING reports) and the
-- working values its index entries hold.
deleteCore :: QCtx -> FkRun -> Snapshot -> Table -> (((Entry, [Value]) -> [Value] -> IO ()) -> IO ()) -> Maybe Ret -> IO Snapshot
deleteCore ctx run snap t source ret = do
  fns <- indexKeyFns ctx t
  treeRef <- newIORef (tblRows t)
  changesRef <- newIORef []
  deletedRef <- newIORef []
  deletedKeysRef <- newIORef []
  source $ \(e, retVals) vals -> do
    cs <- stageIndexChanges fns (Just (vals, eKey e)) Nothing
    modifyIORef' changesRef (cs :)
    modifyIORef' deletedRef (vals :)
    modifyIORef' deletedKeysRef (eKey e :)
    tr <- readIORef treeRef
    tr' <- either throwIO pure (treeRemove tr (eKey e))
    writeIORef treeRef tr'
    retAdd (qcMeter ctx) ret (Just retVals) Nothing
  changes <- reverse <$> readIORef changesRef
  if null changes
    then pure snap
    else do
      tree <- readIORef treeRef
      let perIx = perIndex (length (tblIndexes t)) changes
      t0' <- applyIndexChanges (qcMeter ctx) False t {tblRows = tree} perIx
      deleted <- reverse <$> readIORef deletedRef
      keys <- reverse <$> readIORef deletedKeysRef
      let t' = stageWrites (qcMeter ctx) t keys [] perIx t0'
      syncWrites (qcMeter ctx) (putTable t' snap)
      parentDeleted ctx run (putTable t' snap) (tblName t) deleted

perIndex :: Int -> [[[IxChange]]] -> [[IxChange]]
perIndex n rows = [concat [row !! i | row <- rows] | i <- [0 .. n - 1]]

update :: QCtx -> Snapshot -> Statement -> IO (ExecResult, Snapshot)
update ctx snap st0 = do
  (sc, _, tg, assigns, ret) <- planUpdate ctx snap st0
  let t = tsTable sc
      m = qcMeter ctx
  check <- newChecks ctx sc
  run <- rootRun
  snap' <- updateCore ctx run snap t (targetScan ctx t tg) (map fst assigns) (\_ -> forM assigns $ \(i, ex) -> (,) i <$> exRun ex m) check ret
  fkCheck ctx snap' (flushRun ctx run)
  out <- retFinish m ret
  pure (out, snap')

planUpdate :: QCtx -> Snapshot -> Statement -> IO (TScope, Statement, Target, [(Int, Expression)], Maybe Ret)
planUpdate ctx snap st0 = do
  mv <- prepareViewWrite ctx {qcSnapshot = snap} (updTable st0) WUpdate (Just (map fst (updAssignments st0))) []
  (sc, st) <- case mv of
    Nothing -> (\t -> (tableScope t, st0)) <$> tableOf snap (updTable st0)
    Just vt -> do
      let bt = vtTable vt
      assigns <- forM (zip (updAssignments st0) (vtTargets vt)) $ \((n, e), b) -> do
        e' <- case e of
          Default -> viewSetDefault vt n
          _ -> pure e
        pure (colName (tblColumns bt !! b), e')
      pure (viewTScope vt, st0 {updTable = [tblName bt], updAssignments = assigns})
  let t = tsTable sc
  unless (null (updFrom st)) $ throwIO (featureNotSupported "UPDATE FROM is not implemented yet")
  let cols = tblColumns t
  -- SET can fix the types of parameters used by overloaded calls in WHERE.
  frame <- newFrame
  r <- scopedResolver ctx sc frame (updAlias st)
  targets <- forM (updAssignments st) $ \(n, e) -> case tableColumnIndex t n of
    Just i -> pure (i, e)
    Nothing -> throwIO (undefinedColumn ("column \"" ++ n ++ "\" of relation \"" ++ displayName (tblName t) ++ "\" does not exist"))
  forM_ (zip [0 :: Int ..] targets) $ \(k, (i, _)) -> when (i `elem` map fst (take k targets)) $ throwIO (sqlError "42701" ("multiple assignments to same column \"" ++ colName (cols !! i) ++ "\""))
  assigns <- forM targets $ \(i, e) -> do
    let c = cols !! i
        isDefault = case e of
          Default -> True
          _ -> False
    when ((colIdentity c == 2 || isJust (colGenerated c)) && not isDefault) $ throwIO (sqlError "428C9" ("column \"" ++ colName c ++ "\" can only be updated to DEFAULT"))
    (,) i <$> (if isDefault then defaultExpr r c else resolveAssignmentFolded r e (colType c))
  -- SET generated = DEFAULT changes nothing on its own (§3.2)
  let assignsKept = [(i, x) | (i, x) <- assigns, isNothing (colGenerated (cols !! i))]
  tg <- targetPlan ctx sc frame r (updWhere st)
  ret <- newReturning ctx sc (updAlias st) (updReturning st) False
  pure (sc, st, tg, assignsKept, ret)

-- | The plain-EXPLAIN tree of a mutation (explain.md §4, estimator.md §8.4/§9.3): the DML root over
-- the residual Filter over the target Scan the executor's selector would pick.
mutationNode :: QCtx -> TScope -> Target -> Maybe Ret -> String -> String -> IO ENode
mutationNode ctx sc tg ret label detail = do
  let t = tsTable sc
      n = length (tblColumns t)
  preds <- resolveIndexPredicates (queryHooks ctx) t
  let cands = inventory 0 t preds True (const False) (tgPred tg)
      scored = estimateCandidates t preds cands (tgPred tg) False
      (c, fe) = foldl1 (\a b -> if estCost (snd b) < estCost (snd a) then b else a) scored
      contradiction = tgContradiction tg
  tch <- case tsView sc of
    Just vt -> readIORef (vtTouched vt)
    Nothing -> do
      a <- touched (tgResolver tg)
      b <- maybe (pure IS.empty) (touched . rtResolver) ret
      pure (IS.union a (IS.map (`mod` max 1 n) b))
  let k = IS.size (IS.filter (< n) tch)
      scanE = if contradiction then emptyEst else scanEstimate t preds c
      scan = leafNode ("Scan " ++ displayName (tblName t)) (candidateDetail c ++ (if k > 0 then "; touched=" ++ show k else "")) scanE
      top = case tgPred tg of
        Nothing -> scan
        Just w ->
          let withSub x = x {eUnits = (eUnits x) {uOther = uOther (eUnits x) + subqueryCost (eRows scanE) w}}
              e = if contradiction then Est 0 0 noUnits {uOther = subqueryCost 1 w} else withSub fe
           in ENode "Filter" ("conjuncts=" ++ show (length (conjunctsOf w)) ++ (if contradiction then "; contradiction" else "")) e [scan]
  pure (ENode label detail (enEst top) [top])

-- | The plain-EXPLAIN tree of a DML statement, planned (and validated) without running it.
dmlExplain :: QCtx -> Statement -> IO ENode
dmlExplain ctx st = case st of
  SDelete {} -> do
    (sc, tg, ret) <- planDelete ctx snap st
    mutationNode ctx sc tg ret ("Delete " ++ tblName (tsTable sc)) "-"
  SUpdate {} -> do
    (sc, st', tg, _, ret) <- planUpdate ctx snap st
    mutationNode ctx sc tg ret ("Update " ++ tblName (tsTable sc)) ("sets=" ++ show (length (updAssignments st')))
  SMerge {} -> either pure (\_ -> throwIO (sqlError "XX000" "internal: merge ran")) =<< mergeRun True ctx snap st
  SInsert {} -> do
    let (listed, setTargets) = insertTargets st
    t <- maybe (tableOf snap (insTable st)) (pure . vtTable) =<< prepareViewWrite ctx (insTable st) WInsert listed setTargets
    -- Resolve the source, conflict action and RETURNING together. Shape-only
    -- planning stops before evaluating candidates, defaults or RETURNING.
    probes <- newDmlProbes
    let bound = any (not . isUnboundParam) (qcArgs ctx)
    when bound $ do
      _ <- returningShape (insert ctx {qcShapeOnly = True, qcProbes = Just probes} snap st) snap
      pure ()
    source <- case insQuery st of
      Just q -> do
        node <- if bound then readIORef (dpSource probes) else plExplain <$> planStatement ctx q
        maybe (throwIO (featureNotSupported "EXPLAIN of this plan shape is not implemented yet")) pure node
      Nothing -> do
        let k = if insDefaults st then 1 else length (insRows st)
        pure (leafNode "Values" ("rows=" ++ show k) (Est (fromIntegral k) (fromIntegral k) noUnits))
    let detail = case insConflict st of
          Nothing -> "-"
          Just cf -> if cfNothing cf then "on conflict do nothing" else "on conflict do update"
    pure (ENode ("Insert " ++ tblName t) detail (enEst source) [source])
  _ -> throwIO (featureNotSupported "EXPLAIN of this statement is not implemented yet")
  where
    snap = qcSnapshot ctx

-- | Rewrite every row the source visits with the computed assignments (two-phase: every new row
-- validated and staged, then written), then settle the outgoing foreign keys of the assigned
-- columns and run the parent-side referential closure.
updateCore :: QCtx -> FkRun -> Snapshot -> Table -> ((Entry -> [Value] -> IO ()) -> IO ()) -> [Int] -> ([Value] -> IO [(Int, Value)]) -> ([Value] -> IO ()) -> Maybe Ret -> IO Snapshot
updateCore ctx run snap t source assigned0 compute check ret = do
  let cols = tblColumns t
      m = qcMeter ctx
      -- a generated column referencing a SET target is recomputed, so it changes too (§3.2)
      assigned = assigned0 ++ [i | (i, c) <- zip [0 ..] cols, Just (_, ex) <- [colGenerated c], i `notElem` assigned0, any (\n -> maybe False (`elem` assigned0) (tableColumnIndex t n)) (columnNamesIn ex)]
  fns <- indexKeyFns ctx t
  gen <- prepareGenerated ctx t
  let changed = [i `elem` assigned | i <- [0 .. length cols - 1]]
      pkAssigned = any (`elem` tblPrimaryKey t) assigned
  treeRef <- newIORef (tblRows t)
  physRef <- newIORef (tblRows t)
  replRef <- newIORef (M.empty :: M.Map B.ByteString Entry)
  orderRef <- newIORef []
  changesRef <- newIORef []
  pairsRef <- newIORef []
  oldKeysRef <- newIORef []
  source $ \e vals -> do
    news <- compute vals
    vals' <- gen (Just assigned0) [maybe v id (lookup i news) | (i, v) <- zip [0 ..] vals]
    key <- if null (tblPrimaryKey t) then pure (eKey e) else either throwIO pure (storageKey t vals' 0)
    validateRow' (`elem` assigned) ctx t vals'
    repl <- readIORef replRef
    when (M.member key repl) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ displayName (tblName t) ++ "_pkey\""))
    cs <- stageIndexChanges fns (Just (vals, eKey e)) (Just (vals', key))
    modifyIORef' changesRef (cs :)
    modifyIORef' pairsRef ((vals, vals') :)
    modifyIORef' treeRef (\tr -> either (const tr) id (treeRemove tr (eKey e)))
    when pkAssigned $ modifyIORef' physRef (\tr -> either (const tr) id (treeRemove tr (eKey e)))
    modifyIORef' oldKeysRef (eKey e :)
    row' <- planRow (Just m) pageSizeDefault key vals' (Just (eRow e)) (Just changed) (tblPrimaryKey t)
    writeIORef replRef (M.insert key (Entry key row') repl)
    modifyIORef' orderRef (key :)
    retAdd (qcMeter ctx) ret (Just vals) (Just vals')
  order <- reverse <$> readIORef orderRef
  repl <- readIORef replRef
  forM_ order $ \k -> do
    let entry = repl M.! k
    tr <- readIORef treeRef
    when (isJust (treeGet tr k)) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ displayName (tblName t) ++ "_pkey\""))
    tr' <- either throwIO pure (treePut tr entry)
    writeIORef treeRef tr'
    ph <- readIORef physRef
    ph' <- either throwIO pure (treePut ph entry)
    writeIORef physRef ph'
  changes <- reverse <$> readIORef changesRef
  if null order
    then pure snap
    else do
      phys <- readIORef physRef
      let perIx = perIndex (length (tblIndexes t)) changes
      t0' <- applyIndexChanges (qcMeter ctx) (not pkAssigned) t {tblRows = phys} perIx
      oldKeys <- reverse <$> readIORef oldKeysRef
      let t' = stageWrites m t oldKeys [repl M.! k | k <- order] perIx t0'
      syncWrites m (putTable t' snap)
      pairs <- reverse <$> readIORef pairsRef
      mapM_ (check . snd) pairs
      exclusionCheck ctx t' (zip (map snd pairs) order)
      let snap1 = putTable t' snap
      fkCheck ctx snap1 (\s -> childCheck s t' assigned (map snd pairs))
      parentUpdated ctx run snap1 (tblName t) pairs

-- REINDEX (indexes.md §10) ------------------------------------------------------------------------

-- | Rebuild indexes in place: each target re-admitted and built from the current rows (its CREATE
-- INDEX build scan charged), all before any is installed.
reindex :: QCtx -> Snapshot -> String -> Maybe QName -> Bool -> IO Snapshot
reindex ctx snap target name conc = case target of
  "schema" -> throwIO (featureNotSupported "jed has no schemas; REINDEX SCHEMA is not supported")
  "system" -> do
    when conc $ throwIO (featureNotSupported "cannot reindex system catalogs concurrently")
    checkDb
    pure snap
  "database" -> do
    checkDb
    foldM (\sn t -> rebuildTable sn t) snap (M.elems (snTables snap))
  "index" -> do
    let n = maybe "" last name
        owners = [(t, ix) | t <- M.elems (snTables snap), ix <- tblIndexes t, ixName ix == n]
    case owners of
      ((t, _) : _) | Just [q, _] <- name, tblTemp t /= (q == "temp") -> throwIO (undefinedTable ("relation \"" ++ q ++ "." ++ n ++ "\" does not exist"))
      ((t, ix) : _) -> do
        ix' <- buildIndex ctx t ix {ixTree = emptyTree pageSizeDefault indexCodec, ixGistTree = Nothing, ixGistImage = Nothing}
        pure (putTable (stageBuiltIndex (qcMeter ctx) ix' t {tblIndexes = [if ixName i == n then ix' else i | i <- tblIndexes t]}) snap)
      []
        | relationTaken snap n || n `elem` catalogNames -> throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not an index"))
        | otherwise -> throwIO (undefinedTable ("relation \"" ++ n ++ "\" does not exist"))
  _ -> do
    let n = maybe "" last name
    when (n `elem` catalogNames) $ throwIO (sqlError "42809" ("cannot modify system relation \"" ++ n ++ "\""))
    case lookupTable snap n of
      Just t -> rebuildTable snap t
      Nothing
        | relationTaken snap n -> throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not a table or materialized view"))
        | otherwise -> throwIO (undefinedTable ("relation \"" ++ n ++ "\" does not exist"))
  where
    checkDb = forM_ name $ \qn -> unless (last qn == "main") $
      throwIO (sqlError "0A000" ("can only reindex the currently open database"))
    rebuildTable sn t = do
      ixs <- forM (tblIndexes t) $ \ix -> buildIndex ctx t ix {ixTree = emptyTree pageSizeDefault indexCodec, ixGistTree = Nothing, ixGistImage = Nothing}
      pure (putTable (foldl (\x ix -> stageBuiltIndex (qcMeter ctx) ix x) t {tblIndexes = ixs} ixs) sn)

-- EXCLUDE (gist.md §7) ---------------------------------------------------------------------------

-- | Resolve an EXCLUDE constraint into its backing index: a multi-column GiST index (range_ops `&&`
-- and scalar `=`), or for USING btree a non-unique ordered index over all-`=` elements (§7.2).
exclusionIndex :: QCtx -> Snapshot -> Table -> Constraint -> IO Index
exclusionIndex ctx snap t c = do
  let method = fromMaybe "btree" (conMethod c)
      tname = tblName t
  case method of
    "gist" -> pure ()
    "btree" -> pure ()
    "gin" -> throwIO (featureNotSupported "access method \"gin\" does not support exclusion constraints")
    other -> throwIO (sqlError "42704" ("access method \"" ++ other ++ "\" does not exist"))
  elems <- forM (conExclude c) $ \(e, op) -> do
    col <- case unwrap e of
      ColName [n] -> maybe (throwIO (undefinedColumn ("column \"" ++ n ++ "\" named in key does not exist"))) pure (tableColumnIndex t n)
      Paren (ColName [n]) -> maybe (throwIO (undefinedColumn ("column \"" ++ n ++ "\" named in key does not exist"))) pure (tableColumnIndex t n)
      _ -> throwIO (featureNotSupported "an expression in an exclusion constraint is not supported yet")
    let ty = colType (tblColumns t !! col)
    -- EXCLUDE over a host GiST opclass is a follow-on (host-types.md §7.2)
    when (method == "gist" && isJust (hostInfo ty >>= hiGist)) $ throwIO (featureNotSupported "an exclusion constraint over a host operator class is not supported yet")
    if method == "gist"
      then case op of
        "&&" -> unless (tKind ty == KRange) $ throwIO (sqlError "42704" ("operator &&(" ++ typeName ty ++ ", " ++ typeName ty ++ ") is not a member of operator family"))
        "=" -> do
          when (tKind ty == KRange) $ throwIO (sqlError "42704" ("data type " ++ typeName ty ++ " has no default operator class for access method \"gist\""))
          gistOpclass ty
        _ -> throwIO (featureNotSupported ("operator " ++ op ++ " is not supported in an exclusion constraint yet"))
      else do
        unless (indexable ty && keyable ty) $ throwIO (featureNotSupported ("type " ++ typeName ty ++ " is not indexable"))
        unless (op == "=") $ throwIO (sqlError "42809" ("operator " ++ op ++ " is not a member of operator family"))
    pure (col, op)
  when (method == "gist") $ forM_ (zip [0 :: Int ..] elems) $ \(i, (col, _)) ->
    when (col `elem` map fst (take i elems)) $ throwIO (sqlError "42701" ("column \"" ++ colName (tblColumns t !! col) ++ "\" appears twice in exclusion constraint"))
  frame <- newFrame
  r <- newResolver [] (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  predicate <- forM (conExpr c) $ \w -> do
    validateIndexExpression (unwrap w)
    pe <- resolve r w (Just tBool)
    when (exType pe /= tBool) $ throwIO (typeMismatch "argument of WHERE must be type boolean")
    immutableCheck r "predicate" (unwrap w)
    pure (case w of Stored txt ex -> (txt, ex); ex -> ("", ex))
  let name = fromMaybe (autoNameJoined snap tname (foldr1 (\a b -> a ++ "_" ++ b) [colName (tblColumns t !! col) | (col, _) <- elems]) "excl") (conName c)
  when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("constraint name \"" ++ name ++ "\" is reserved"))
  when (relationTaken snap name) $ throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
  let keys = [IndexKey col Nothing (colType (tblColumns t !! col)) False False "C" | (col, _) <- elems]
  pure (Index name keys False True predicate (if method == "gist" then 2 else 0) (emptyTree pageSizeDefault indexCodec) (map snd elems) Nothing Nothing [])

-- | The end-state exclusion probe (gist.md §7): each placed row against every other participating
-- row of the final index. A row with a NULL excluded column or outside the predicate is exempt.
exclusionCheck :: QCtx -> Table -> [([Value], B.ByteString)] -> IO ()
exclusionCheck ctx t placed = forM_ [ix | ix <- tblIndexes t, not (null (ixExclude ix))] $ \ix -> unless (null placed) $ do
  fn <- indexKeyFn ctx t ix
  let violation = sqlError "23P01" ("conflicting key value violates exclusion constraint \"" ++ ixName ix ++ "\"")
  if ixKind ix == 2
    then do
      let ops = [gistOpFor (ikType k) | k <- ixKeys ix]
          leaves = [lf | e <- treeEntries (ixTree ix), Right lf <- [decodeGistLeaf ops (eKey e)]]
          tree = fromMaybe (buildGist ops leaves) (ixGistTree ix)
          strats = [if op == "&&" then GOverlaps else GEqual | op <- ixExclude ix]
      forM_ placed $ \(vals, key) -> do
        es <- fn vals key
        forM_ (take 1 es) $ \e -> case decodeGistLeaf ops (ieKey e) of
          Right (bounds, _) -> do
            let qs = [case b of GRange rg -> QRange rg; GScalar lo _ -> QScalar lo | b <- bounds]
                (hits, _, _) = searchGist tree qs strats
            when (any (/= key) hits) $ throwIO violation
          Left _ -> pure ()
    else forM_ placed $ \(vals, key) -> do
      es <- if any (\k -> isNull (vals !! ikColumn k)) (ixKeys ix) then pure [] else fn vals key
      forM_ (take 1 es) $ \e -> do
        let prefix = B.take (B.length (ieKey e) - ieSkey e) (ieKey e)
            hits = treeRange (ixTree ix) (Just (prefix, True)) (fmap (\u -> (u, False)) (prefixAfter prefix))
        when (any (\h -> B.drop (B.length prefix) (eKey h) /= key) hits) $ throwIO violation

-- | Whether an exclusion constraint excludes a proposed row against the stored rows or the given
-- earlier rows (ON CONFLICT DO NOTHING arbitration, gist.md §7).
exclusionConflict :: QCtx -> Table -> Index -> [Value] -> [[Value]] -> IO Bool
exclusionConflict ctx t ix vals earlier = do
  fn <- indexKeyFn ctx t ix
  let exempt vs = any (\k -> isNull (vs !! ikColumn k)) (ixKeys ix)
      entryOf vs = if exempt vs then pure Nothing else fmap (\es -> case es of (e : _) -> Just e; [] -> Nothing) (fn vs B.empty)
  me <- entryOf vals
  case me of
    Nothing -> pure False
    Just e
      | ixKind ix == 2 -> do
          let ops = [gistOpFor (ikType k) | k <- ixKeys ix]
              strats = [if op == "&&" then GOverlaps else GEqual | op <- ixExclude ix]
              queryOf bs = [case b of GRange rg -> QRange rg; GScalar lo _ -> QScalar lo | b <- bs]
          case decodeGistLeaf ops (ieKey e) of
            Left _ -> pure False
            Right (bounds, _) -> do
              let leaves = [lf | x <- treeEntries (ixTree ix), Right lf <- [decodeGistLeaf ops (eKey x)]]
                  (hits, _, _) = searchGist (fromMaybe (buildGist ops leaves) (ixGistTree ix)) (queryOf bounds) strats
              others <- mapM entryOf earlier
              let pairwise = or [leafMatches ob (queryOf bounds) strats | Just oe <- others, Right (ob, _) <- [decodeGistLeaf ops (ieKey oe)]]
              pure (not (null hits) || pairwise)
      | otherwise -> do
          let prefix = B.take (B.length (ieKey e) - ieSkey e) (ieKey e)
              stored = treeRange (ixTree ix) (Just (prefix, True)) (fmap (\u -> (u, False)) (prefixAfter prefix))
          others <- mapM entryOf earlier
          pure (not (null stored) || or [B.take (B.length (ieKey oe) - ieSkey oe) (ieKey oe) == prefix | Just oe <- others])

-- MERGE (merge.md) ---------------------------------------------------------------------------------

-- | One phase-1 action, in action-list order.
data MAction
  = MIns [Value] [Value] -- ^ new row, source row
  | MUpd [Value] B.ByteString [Value] [Int] [Value] -- ^ old row, old key, new row, assigned, source row
  | MDel [Value] B.ByteString [Value] -- ^ old row, key, source row

data MClause = MClause
  { mcKind :: String
  , mcCond :: Maybe Expression
  , mcAction :: String
  , mcAssigns :: [(Int, Expression)]
  , mcInsert :: [Expression]
  }

merge :: QCtx -> Snapshot -> Statement -> IO (ExecResult, Snapshot)
merge ctx snap st = either (\_ -> throwIO (sqlError "XX000" "internal: merge explained")) pure =<< mergeRun False ctx snap st

-- | Plan a MERGE and either run it or (explain) render its plan (explain.md §5, estimator.md §9.4).
mergeRun :: Bool -> QCtx -> Snapshot -> Statement -> IO (Either ENode (ExecResult, Snapshot))
mergeRun explainOnly ctx0 snap st = do
  let ctx = ctx0 {qcSnapshot = snap}
      m = qcMeter ctx
      qn = mrgTable st
      whens0 = mrgWhens st
  when (null whens0) $ throwIO (syntaxError "syntax error at end of input")
  -- a clause after an unconditional clause of its kind can never run
  forM_ (zip [0 :: Int ..] whens0) $ \(i, w) ->
    when (any (\p -> mwKind p == mwKind w && isNothing (mwCondition p)) (take i whens0)) $
      throwIO (syntaxError "unreachable WHEN clause specified after unconditional WHEN clause")
  -- the target: a table, or an updatable view validated clause by clause (views.md §15.8)
  (sc, whens) <- case lookupTable snap (last qn) of
    Just t | last qn `notElem` catalogNames -> pure (tableScope t, map (\w -> (w, [])) whens0)
    _ | Just _ <- M.lookup (last qn) (snViews snap) -> do
          prepared <- forM whens0 $ \w -> case mwAction w of
            "nothing" -> pure (w, Nothing)
            "delete" -> (,) w <$> prepareViewWrite ctx qn WDelete Nothing []
            "update" -> (,) w <$> prepareViewWrite ctx qn WUpdate (Just (map fst (mwAssignments w))) []
            _ -> do
              let names = map vcName (viewColumns ((snViews snap) M.! last qn))
                  listed
                    | mwDefaults w = Just []
                    | null (mwColumns w) = Just (take (length (mwValues w)) names)
                    | otherwise = Just (mwColumns w)
              (,) w <$> prepareViewWrite ctx qn WInsert listed []
          base <- case [vt | (_, Just vt) <- prepared] of
            (vt : _) -> pure vt
            [] -> maybe (throwIO (undefinedTable ("relation \"" ++ last qn ++ "\" does not exist"))) pure =<< prepareViewWrite ctx qn WDelete Nothing []
          let bt = vtTable base
              colOf b = colName (tblColumns bt !! b)
          ws <- forM prepared $ \(w, mvt) -> case (mwAction w, mvt) of
            ("update", Just vt) -> do
              sets <- forM (zip (mwAssignments w) (vtTargets vt)) $ \((cn, e), b) -> do
                e' <- case e of
                  Default -> viewSetDefault vt cn
                  _ -> pure e
                pure (colOf b, e')
              pure (w {mwAssignments = sets}, [])
            ("insert", Just vt) -> do
              defs <- forM (vtDefaults vt) $ \(b, (vn, cn, txt)) -> (,) b <$> viewDefaultExpr vn cn (fromMaybe "" txt)
              pure (w {mwColumns = if mwDefaults w then [] else map colOf (vtTargets vt)}, defs)
            _ -> pure (w, [])
          pure (viewTScope base, ws)
    _ -> (\t -> (tableScope t, map (\w -> (w, [])) whens0)) <$> tableOf snap qn
  let t = tsTable sc
      tname = tblName t
      cols = tblColumns t
      n = length cols
      tlabel = fromMaybe (tsName sc) (mrgAlias st)
      srcLabel = case mrgSource st of
        FTable q a _ -> Just (fromMaybe (last q) a)
        FDerived _ a _ _ -> a
        FFunction fc a _ _ _ -> Just (fromMaybe (fName fc) a)
        FGrouped _ a _ -> a
        _ -> Nothing
  when (srcLabel == Just tlabel) $ throwIO (sqlError "42712" ("name \"" ++ tlabel ++ "\" specified more than once"))
  -- the source: SELECT * FROM source_ref, buffered (§3)
  rel <- planFrom ctx (mrgSource st)
  -- a target labeled like one of a joined source's inner relations: a qualified reference to that
  -- label in the MERGE's own clauses names two relations (§2)
  when (isNothing srcLabel && tlabel `elem` relLabels rel) $ do
    let exprs = mrgOn st : concat [maybe [] pure (mwCondition w) ++ map snd (mwAssignments w) ++ mwValues w | w <- whens0] ++ maybe [] (map itemExpr . retItems) (mrgReturning st)
        refs e = case e of
          ColName (q : _ : _) | q == tlabel -> True
          Star [q] | q == tlabel -> True
          _ -> any refs (children e)
    when (any refs exprs) $ throwIO (sqlError "42P09" ("table reference \"" ++ tlabel ++ "\" is ambiguous"))
  let srcBs = relBindings rel
      srcNulls = map (nullOf . bType) srcBs
      tgtNulls = map (nullOf . colType) cols
  fBoth <- newFrame
  fSrc <- newFrame
  fTgt <- newFrame
  (tbs, tvirt) <- tsOpen sc fBoth (Just tlabel)
  let o = max n (length tbs)
      pads = [binding ["$pad"] ("$pad" ++ show i) tUnknown | i <- [length tbs .. o - 1]]
      bothRow tgt src = tgt ++ replicate (o - n) (nullOf tUnknown) ++ src
  rBoth0 <- newResolver (qcArgs ctx) (tbs ++ pads ++ srcBs) fBoth Nothing (queryHooks ctx) (Just m)
  let rBoth = rBoth0 {rVirtual = tvirt}
  rSrc <- newResolver (qcArgs ctx) srcBs fSrc Nothing (queryHooks ctx) (Just m)
  rTgt <- scopedResolver ctx sc fTgt (Just tlabel)
  writeIORef (rFold rBoth) True
  -- target rows are the rows a view shows: its WHERE chain leads the join condition
  viewOn <- tsFilters sc fBoth
  onUser <- filterPredicate rBoth (mrgOn st)
  markKeyBound ctx onUser
  when (exType onUser /= tBool) $ throwIO (typeMismatch "argument of MERGE ON must be type boolean")
  let onE = fromMaybe onUser (andChain (viewOn ++ [onUser]))
  viewTgt <- andChain <$> tsFilters sc fTgt
  clauses <- forM whens $ \(w, viewDefs) -> do
    let r = case mwKind w of
          "matched" -> rBoth
          "source" -> rTgt
          _ -> rSrc
    -- a WHEN condition keeps source order (not a filter context's cost order)
    cond <- forM (mwCondition w) $ \c -> do
      e <- writtenPredicate r c
      when (exType e /= tBool) $ throwIO (typeMismatch "argument of WHEN must be type boolean")
      pure e
    assigns <- foldM (\acc (cn, e) -> do
        i <- maybe (throwIO (undefinedColumn ("column \"" ++ cn ++ "\" of relation \"" ++ tname ++ "\" does not exist"))) pure (tableColumnIndex t cn)
        when (i `elem` map fst acc) $ throwIO (sqlError "42701" ("multiple assignments to same column \"" ++ cn ++ "\""))
        let c = cols !! i
            isDef = case e of
              Default -> True
              _ -> False
        when ((colIdentity c == 2 || isJust (colGenerated c)) && not isDef) $ throwIO (sqlError "428C9" ("column \"" ++ cn ++ "\" can only be updated to DEFAULT"))
        x <- if isDef then defaultExpr r c else resolveAssignmentFolded r e (colType c)
        pure (if isJust (colGenerated c) then acc else acc ++ [(i, x)])) [] (mwAssignments w)
    ins <-
      if mwAction w /= "insert"
        then pure []
        else do
          targets <- if null (mwColumns w) then pure [0 .. n - 1] else forM (mwColumns w) $ \cn -> maybe (throwIO (undefinedColumn ("column \"" ++ cn ++ "\" of relation \"" ++ tname ++ "\" does not exist"))) pure (tableColumnIndex t cn)
          when (length (nub targets) /= length targets) $ throwIO (sqlError "42701" "column specified more than once")
          unless (mwDefaults w) $ do
            when (length (mwValues w) > length targets) $ throwIO (syntaxError "INSERT has more expressions than target columns")
            when (length (mwValues w) < length targets && not (null (mwColumns w))) $ throwIO (syntaxError "INSERT has more target columns than expressions")
          let assigned = M.fromList (zip targets (if mwDefaults w then [] else mwValues w))
              fill c i = case lookup i viewDefs of
                Just e
                  | colIdentity c /= 0 && mwOverriding w == Just "user" -> defaultExpr rSrc c
                  | otherwise -> do
                      when (colIdentity c == 2 && mwOverriding w /= Just "system") $ throwIO (identityAlways c)
                      resolveAssignmentFolded rSrc e (colType c)
                Nothing -> defaultExpr rSrc c
          forM_ [(i, c) | (i, c) <- zip [0 :: Int ..] cols, isJust (colGenerated c)] $ \(i, c) -> case M.lookup i assigned of
            Just Default -> pure ()
            Just _ -> throwIO (identityAlways c)
            Nothing -> when (isJust (lookup i viewDefs)) $ throwIO (identityAlways c)
          forM (zip [0 ..] cols) $ \(i, c) -> case M.lookup i assigned of
            Just Default -> fill c i
            Just e
              | colIdentity c /= 0 && mwOverriding w == Just "user" -> defaultExpr rSrc c
              | otherwise -> do
                  when (colIdentity c == 2 && mwOverriding w /= Just "system") $ throwIO (identityAlways c)
                  resolveAssignmentFolded rSrc e (colType c)
            Nothing -> fill c i
    pure (MClause (mwKind w) cond (mwAction w) assigns ins)
  -- RETURNING: the source relation, then the target, then old./new. (§7)
  actionRef <- newIORef "INSERT"
  when (qcShapeOnly ctx && isNothing (mrgReturning st)) $ throwIO (ReturningShape [] [])
  ret <- forM (mrgReturning st) $ \rt -> do
    let oldA = retOld rt
        newA = retNew rt
        taken = tlabel : maybe [] pure srcLabel
        oldVis = oldA `notElem` taken
        newVis = newA `notElem` taken
    fRet <- newFrame
    fT <- newFrame
    fO <- newFrame
    fN <- newFrame
    (rtT, rtTv) <- tsOpen sc fT (Just tlabel)
    (rtO, rtOv) <- if oldVis then tsOpen sc fO (Just oldA) else pure ([], IM.empty)
    (rtN, rtNv) <- if newVis then tsOpen sc fN (Just newA) else pure ([], IM.empty)
    let s0 = length srcBs
        -- every target-side binding is virtual over its own frame (the base row at slot 0)
        slotted bs fr = IM.fromList [(i, pure (Expression (bType b) (\_ -> readSlot fr i) False (bColl b) Nothing (NColumn i) Nothing Nothing Nothing)) | (i, b) <- zip [0 ..] bs]
        virtOf bs v fr = IM.union v (slotted bs fr)
        k1 = s0 + length rtT
        k2 = k1 + length rtO
        bs = srcBs ++ rtT ++ [b {bQualifiedOnly = True} | b <- rtO] ++ [b {bQualifiedOnly = True} | b <- rtN]
        virt = IM.unions [IM.mapKeys (+ s0) (virtOf rtT rtTv fT), IM.mapKeys (+ k1) (virtOf rtO rtOv fO), IM.mapKeys (+ k2) (virtOf rtN rtNv fN)]
    r0 <- newResolver (qcArgs ctx) bs fRet Nothing (queryHooks ctx) (Just m)
    let h = rHooks r0
        actionE = mkExpr tText (\_ -> vText <$> readIORef actionRef)
        r = r0 {rVirtual = virt, rHooks = h {hkCall = \r' f -> if fName f == "merge_action" then pure (Just actionE) else hkCall h r' f}}
        srcStar q = [b | b <- srcBs, not (bQualifiedOnly b), maybe True (\x -> not (null (bQualifier b)) && last (bQualifier b) == x) q]
        refOf b = if null (bQualifier b) then ColName [bName b] else ColName [last (bQualifier b), bName b]
        tgtCols q = forM (tsColumns sc) $ \c -> (,) c <$> resolve r (ColName [q, c]) Nothing
    parts <- fmap concat . forM (retItems rt) $ \it -> case itemExpr it of
      Star [] -> do
        a <- forM (srcStar Nothing) $ \b -> (,) (bName b) <$> resolve r (refOf b) Nothing
        b <- tgtCols tlabel
        pure (a ++ b)
      Star q
        | last q == tlabel || (oldVis && last q == oldA) || (newVis && last q == newA) -> tgtCols (last q)
        | otherwise -> do
            let bsq = srcStar (Just (last q))
            when (null bsq) $ throwIO (undefinedTable ("missing FROM-clause entry for table \"" ++ last q ++ "\""))
            forM bsq $ \b -> (,) (bName b) <$> resolve r (refOf b) Nothing
      e -> do
        x <- resolveFolded r e Nothing
        pure [(fromMaybe (outputName e) (itemAlias it), x)]
    when (qcShapeOnly ctx) $ throwIO (ReturningShape (map fst parts) (map (exType . snd) parts))
    pure (fRet, fT, fO, fN, parts)
  check <- newChecks ctx sc
  -- the target probe: the join condition with the source columns as sibling sources (§3)
  preds <- resolveIndexPredicates (queryHooks ctx) t
  let cands = inventory 0 t preds True (>= o) (Just onE)
      scored = estimateCandidates t preds cands (Just onE) False
      probe = fst (foldl1 (\a b -> if estCost (snd b) < estCost (snd a) then b else a) scored)
      fullScan = head (inventory 0 t preds True (const False) Nothing)
      -- NOT MATCHED BY SOURCE reads the rows the target shows: through a view, the §9.3 selected
      -- scan under the view's WHERE (estimator.md §9.4)
      (sourceScan, sourceFilterEst) = case viewTgt of
        Nothing -> (fullScan, Nothing)
        Just w ->
          let vc = inventory 0 t preds True (const False) (Just w)
              (c, fe) = foldl1 (\a b -> if estCost (snd b) < estCost (snd a) then b else a) (estimateCandidates t preds vc (Just w) False)
           in (c, Just (w, fe))
      bySource = any ((== "source") . mcKind) clauses
      -- the hash form (merge.md §3): a full-scan probe, a structurally non-trapping join condition,
      -- and target = source equalities over one keyable type, in conjunct order
      conj = conjunctsOf onE
      leafOk x = case (exFolded x, exNode x) of
        (Just _, _) -> True
        (_, NColumn _) -> True
        _ -> False
      leafSafe c = case exNode c of
        NCompare op x y -> op `elem` ["=", "<>"] && leafOk x && leafOk y
        _ -> False
      keyOf c = case exNode c of
        NCompare "=" x y | NColumn a <- exNode x, NColumn b <- exNode y, isNothing (exFolded x), isNothing (exFolded y), exType x == exType y, keyable (exType x) ->
          if a < n && b >= o then Just (a, b, exType x, exStats x) else if b < n && a >= o then Just (b, a, exType x, exStats y) else Nothing
        _ -> Nothing
      keyable ty = tKind ty `notElem` [KComposite, KRecord, KJson, KJsonb, KJsonpath] && (tKind ty `notElem` [KArray, KRange] || maybe False (\e -> tKind e `notElem` [KComposite, KRecord, KJson, KJsonb, KJsonpath, KArray]) (tElement ty))
      hashKeys = [k | Just k <- map keyOf conj]
      hashEligible = cKind probe == AkFull && all leafSafe conj && not (null hashKeys)
      keyWidth (_, _, ty, stats) = let w = hashWidth ty in if valueWidth ty > 0 && tKind ty `notElem` [KText, KBytea, KDecimal] then w else maybe w id (stats >>= stWidth)
      probeEstOf sEst' =
        let rs = eRows sEst'
            repeatE e = Est (satMulE (eRows e) rs) (satMulE (eLogical e) rs) (repeatUnits rs (eUnits e))
         in repeatE (snd (foldl1 (\a b -> if estCost (snd b) < estCost (snd a) then b else a) scored))
      -- (nested units, hash units, matched pairs) over a source estimate (estimator.md §9.4)
      loopUnits sEst' =
        let pEst = probeEstOf sEst'
            fE = scanEstimate t preds fullScan
            rs = eRows sEst'
            mRows = eRows pEst
            kN = fromIntegral (length hashKeys)
            w = foldl satAddE 0 (map keyWidth hashKeys)
            nested = addUnits (eUnits sEst') (eUnits pEst)
            hashed = addUnits (addUnits (eUnits sEst') (eUnits fE)) noUnits {uOther = satAddE (satMulE (eRows fE) w) (satAddE (satMulE rs w) (satMulE mRows (satAddE (satMulE 4 kN) w))), uOps = satMulE (opNodes onE) mRows}
         in (nested, hashed, mRows)
      sourceSelect = SSelect (Select [Item (Star []) Nothing] Nothing [] Nothing Nothing False [mrgSource st] [] Nothing [] [] False)
  useHash <-
    if hashEligible
      then do
        spNoCte <- unmetered m (planStatement ctx {qcCtes = M.empty} sourceSelect) `catch` (\(_ :: SqlError) -> unmetered m (planStatement ctx sourceSelect))
        let (nu, hu, _) = loopUnits (maybe emptyEst enEst (plExplain spNoCte))
        pure (unitsCost hu < unitsCost nu)
      else pure False
  if explainOnly
    then do
      sp <- planStatement ctx sourceSelect
      sourceNode <- maybe (throwIO (featureNotSupported "EXPLAIN of this plan shape is not implemented yet")) pure (plExplain sp)
      tch <- case tsView sc of
        Just vt -> readIORef (vtTouched vt)
        Nothing -> do
          a <- touched rBoth
          b <- touched rTgt
          rs' <- forM ret $ \_ -> pure IS.empty
          pure (IS.unions (IS.filter (< n) a : b : maybe [] pure rs'))
      let k = IS.size (IS.filter (< n) tch)
          touchedNote = if k > 0 then "; touched=" ++ show k else ""
          sEst = enEst sourceNode
          rs = eRows sEst
          repeatE e = Est (satMulE (eRows e) rs) (satMulE (eLogical e) rs) (repeatUnits rs (eUnits e))
          probeEst = repeatE (snd (foldl1 (\a b -> if estCost (snd b) < estCost (snd a) then b else a) scored))
          scanRep = repeatE (scanEstimate t preds probe)
          outerDetail = unwords [if w == "join" then "outer" else w | w <- words (candidateDetail probe {cSibling = False})]
          scanNode = leafNode ("Scan " ++ displayName tname) (outerDetail ++ touchedNote) scanRep
          (_, hashU, mRows) = loopUnits sEst
          onNote = "on:conjuncts=" ++ show (length (conjunctsOf onE))
          onVerbose = "on=" ++ filterSpell [onE]
          loop
            | useHash =
                let keysNote = "left; keys=" ++ show (length hashKeys) ++ "; "
                 in (ENode "Hash Join" (keysNote ++ onNote) (Est mRows mRows hashU) [sourceNode, leafNode ("Scan " ++ displayName tname) ("Full scan" ++ touchedNote) (scanEstimate t preds fullScan)]) {enVerbose = Just (keysNote ++ onVerbose)}
            | otherwise = (ENode "Nested Loop" ("left; " ++ onNote) (Est (eRows probeEst) (eLogical probeEst) (addUnits sEst' (eUnits probeEst))) [sourceNode, scanNode]) {enVerbose = Just ("left; " ++ onVerbose)}
          sEst' = eUnits sEst
          scanE = scanEstimate t preds sourceScan
          scanLeaf = leafNode ("Scan " ++ displayName tname) (candidateDetail sourceScan ++ touchedNote) scanE
          (fullE, fullNode) = case sourceFilterEst of
            Nothing -> (scanE, scanLeaf)
            Just (w, fe) -> (fe, ENode "Filter" ("conjuncts=" ++ show (length (conjunctsOf w))) fe [scanLeaf])
          rootRows = if bySource then satAddE rs (eRows fullE) else rs
          rootUnits = if bySource then addUnits (eUnits (enEst loop)) (eUnits fullE) else eUnits (enEst loop)
      pure (Left (ENode ("Merge " ++ tname) ("when=" ++ show (length whens)) (Est rootRows rootRows rootUnits) (loop : [fullNode | bySource])))
    else do
      -- under EXPLAIN ANALYZE the source runs as the rendered SELECT * plan (its probes attribute
      -- the source's work; its root charges each source row's row_produced)
      source <- case qcProbes ctx of
        Just dp -> do
          sp <- planStatement ctx sourceSelect
          writeIORef (dpSource dp) (plExplain sp)
          pure (\sink -> plRun sp m sink)
        Nothing -> pure (\sink -> relRun rel m (\row -> charge m costRowProduced >> guard m >> sink row))
      Right <$> mergeExec ctx m t sc clauses ret check probe fullScan sourceScan source fBoth fSrc fTgt bothRow tgtNulls srcNulls onE viewTgt actionRef (if useHash then Just [(a, b, ty) | (a, b, ty, _) <- hashKeys] else Nothing)

mergeExec ctx m t sc clauses ret check probe fullScan sourceScan source fBoth fSrc fTgt bothRow tgtNulls srcNulls onE viewTgt actionRef hashForm = do
  let tname = tblName t
      n = length (tblColumns t)
      snap = qcSnapshot ctx
      loopStage = fmap dpFilter (qcProbes ctx)
      probeStage = fmap dpScan (qcProbes ctx)
      fullStage = fmap dpFull (qcProbes ctx)
  -- phase 1: the matching pass
  runInits ctx m
  srcRef <- newIORef []
  source (\row -> do
    modifyIORef' srcRef (row :)
    pure True)
  srcRows <- reverse <$> readIORef srcRef
  actsRef <- newIORef []
  affected <- newIORef (S.empty :: S.Set B.ByteString)
  matchedKeys <- newIORef (S.empty :: S.Set B.ByteString)
  let truthy v = not (isNull v) && boolOf v
      choose kind setFrames = go [c | c <- clauses, mcKind c == kind]
        where
          go [] = pure Nothing
          go (c : cs) = do
            setFrames
            ok <- maybe (pure True) (\e -> truthy <$> exRun e m) (mcCond c)
            if ok then pure (Just c) else go cs
      act c tgt srcRow setFrames = case mcAction c of
        "nothing" -> pure ()
        "insert" -> do
          setFrame fSrc srcRow
          gen <- prepareGenerated ctx t
          vals <- mapM (\e -> exRun e m) (mcInsert c) >>= gen Nothing
          validateRow ctx t vals
          modifyIORef' actsRef (MIns vals srcRow :)
        kind -> do
          let Just (old, key) = tgt
          aff <- readIORef affected
          when (S.member key aff) $ throwIO (sqlError "21000" "MERGE command cannot affect row a second time")
          modifyIORef' affected (S.insert key)
          if kind == "delete"
            then modifyIORef' actsRef (MDel old key srcRow :)
            else do
              setFrames
              news <- forM (mcAssigns c) $ \(i, e) -> (,) i <$> exRun e m
              gen <- prepareGenerated ctx t
              vals <- gen (Just (map fst (mcAssigns c))) [maybe v id (lookup i news) | (i, v) <- zip [0 ..] old]
              validateRow' (\i -> i `elem` map fst (mcAssigns c) || isJust (colGenerated (tblColumns t !! i))) ctx t vals
              modifyIORef' actsRef (MUpd old key vals (map fst (mcAssigns c)) srcRow :)
  -- the hash form builds over one full target scan before the first source row (merge.md §3)
  table <- case hashForm of
    Nothing -> pure Nothing
    Just keys -> do
      entries <- atStage m probeStage (runAccess m t fullScan)
      built <- fmap catMaybes . forM entries $ \e -> do
        vals <- atStage m probeStage $ do
          chargeN m costStorageRowRead
          guard m
          tableRowValues t e
        k <- atStage m loopStage (keyTuple m costHashBuild [(vals !! a, ty) | (a, _, ty) <- keys])
        pure (fmap (\bytes -> (fnv1a bytes, [(bytes, e, vals)])) k)
      pure (Just (keys, M.fromListWith (flip (++)) built))
  forM_ srcRows $ \srcRow -> do
    guard m
    setFrame fBoth (bothRow tgtNulls srcRow)
    candidates <- case table of
      Nothing -> do
        entries <- atStage m probeStage (runAccess m t probe)
        forM entries $ \e -> do
          vals <- atStage m probeStage $ do
            chargeN m costStorageRowRead
            guard m
            tableRowValues t e
          pure (e, vals)
      Just (keys, tbl) -> atStage m loopStage $ do
        let both = bothRow tgtNulls srcRow
        k <- keyTuple m costHashProbe [(both !! b, ty) | (_, b, ty) <- keys]
        case k of
          Nothing -> pure []
          Just bytes -> fmap catMaybes . forM (M.findWithDefault [] (fnv1a bytes) tbl) $ \(eb, e, vals) -> do
            guard m
            chargeN m (costHashProbe * fromIntegral (max 1 (min (B.length eb) (B.length bytes))))
            pure (if eb == bytes then Just (e, vals) else Nothing)
    anyMatch <- newIORef False
    forM_ candidates $ \(e, vals) -> do
      let frames = setFrame fBoth (bothRow vals srcRow)
      frames
      v <- atStage m loopStage (exRun onE m)
      when (truthy v) $ do
        writeIORef anyMatch True
        modifyIORef' matchedKeys (S.insert (eKey e))
        c <- choose "matched" frames
        forM_ c $ \cl -> act cl (Just (vals, eKey e)) srcRow frames
    am <- readIORef anyMatch
    unless am $ do
      c <- choose "target" (setFrame fSrc srcRow)
      forM_ c $ \cl -> act cl Nothing srcRow (setFrame fSrc srcRow)
  when (any ((== "source") . mcKind) clauses) $ do
    mk <- readIORef matchedKeys
    entries <- atStage m fullStage (runAccess m t sourceScan)
    forM_ entries $ \e -> do
      vals <- atStage m fullStage $ do
        chargeN m costStorageRowRead
        guard m
        tableRowValues t e
      setFrame fTgt vals
      shown <- maybe (pure True) (\w -> truthy <$> exRun w m) viewTgt
      unless (S.member (eKey e) mk || not shown) $ do
        let frames = setFrame fTgt vals
        c <- choose "source" frames
        forM_ c $ \cl -> act cl (Just (vals, eKey e)) srcNulls frames
  acts <- reverse <$> readIORef actsRef
  -- end-state validation and the writes (§5/§6)
  fns <- indexKeyFns ctx t
  let vacated = [k | a <- acts, k <- case a of MUpd _ k _ _ _ -> [k]; MDel _ k _ -> [k]; _ -> []]
  tree0 <- either throwIO pure (foldM treeRemove (tblRows t) vacated)
  (treeF, rowIdF, changesRev, placedRev) <- foldM (\(tr, rid, chs, pl) a -> case a of
      MDel old k _ -> do
        cs <- stageIndexChanges fns (Just (old, k)) Nothing
        pure (tr, rid, cs : chs, pl)
      MIns vals _ -> do
        key <- either throwIO pure (storageKey t vals rid)
        when (isJust (treeGet tr key)) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ primaryKeyName tname ++ "\""))
        row <- planRow (Just m) pageSizeDefault key vals Nothing Nothing (tblPrimaryKey t)
        tr' <- either throwIO pure (treePut tr (Entry key row))
        cs <- stageIndexChanges fns Nothing (Just (vals, key))
        pure (tr', if null (tblPrimaryKey t) then rid + 1 else rid, cs : chs, (vals, key) : pl)
      MUpd old ok vals assigned _ -> do
        key <- if null (tblPrimaryKey t) then pure ok else either throwIO pure (storageKey t vals 0)
        when (isJust (treeGet tr key)) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ primaryKeyName tname ++ "\""))
        let changed = [i `elem` assigned | i <- [0 .. n - 1]]
        row <- planRow (Just m) pageSizeDefault key vals Nothing (Just changed) (tblPrimaryKey t)
        tr' <- either throwIO pure (treePut tr (Entry key row))
        cs <- stageIndexChanges fns (Just (old, ok)) (Just (vals, key))
        pure (tr', rid, cs : chs, (vals, key) : pl)) (tree0, tblNextRowId t, [], []) acts
  let perIxM = perIndex (length (tblIndexes t)) (reverse changesRev)
  t0' <- applyIndexChanges (qcMeter ctx) False t {tblRows = treeF, tblNextRowId = rowIdF} perIxM
  let t' = stageWrites m t vacated [e | (_, key) <- reverse placedRev, Just e <- [treeGet treeF key]] perIxM t0'
  syncWrites m (putTable t' snap)
  -- a view's check option: every inserted and updated row (views.md §15.8)
  forM_ acts $ \a -> case a of
    MIns v _ -> check v
    MUpd _ _ v _ _ -> check v
    _ -> pure ()
  exclusionCheck ctx t' (reverse placedRev)
  modifyIORef' (mAffected (qcMeter ctx)) (+ fromIntegral (length acts))
  let snap1 = putTable t' snap
  fkCheck ctx snap1 (\s -> childCheck s t' [0 .. n - 1] [v | MIns v _ <- acts])
  forM_ [(v, as) | MUpd _ _ v as _ <- acts] $ \(v, as) -> fkCheck ctx snap1 (\s -> childCheck s t' as [v])
  -- RETURNING projects one row per action, before the writes publish
  out <- case ret of
    Nothing -> pure (ExecResult [] [] [])
    Just (fRet, fT, fO, fN, parts) -> do
      rows <- forM acts $ \a -> do
        let (action, src, tgt, old, new) = case a of
              MIns v s -> ("INSERT", s, v, tgtNulls, v)
              MUpd ov _ v _ s -> ("UPDATE", s, v, ov, v)
              MDel ov _ s -> ("DELETE", s, ov, ov, tgtNulls)
        writeIORef actionRef (action :: String)
        setFrame fRet src
        setFrame fT tgt
        setFrame fO old
        setFrame fN new
        charge m costRowProduced
        guard m
        vs <- mapM (\(_, e) -> exRun e m) parts
        when (memActive m) $ admitBytes m "returning row" (rowBytes vs)
        pure vs
      pure (ExecResult (map fst parts) (map (exType . snd) parts) rows)
  run <- rootRun
  snap2 <- parentDeleted ctx run snap1 tname [ov | MDel ov _ _ <- acts]
  snap3 <- parentUpdated ctx run snap2 tname [(ov, v) | MUpd ov _ v _ _ <- acts]
  fkCheck ctx snap3 (flushRun ctx run)
  pure (out, if null acts then snap else snap3)

-- FOREIGN KEY enforcement (constraints.md §6) -----------------------------------------------------

-- | One statement's referential closure: the generated-action depth and the deferred NO ACTION /
-- RESTRICT checks, settled once the outermost statement's actions have all run (§6.6).
data FkRun = FkRun {frDepth :: Int, frQueue :: IORef [Deferred]}

data Deferred = Deferred {dParent :: Name, dChild :: Name, dFk :: ForeignKey, dTuple :: [Value], dUpdate :: Bool}

-- | A foreign-key check now, or queued for the end of a data-modifying WITH (writable-cte.md §7),
-- where it runs against the statement's final state.
fkCheck :: QCtx -> Snapshot -> (Snapshot -> IO ()) -> IO ()
fkCheck ctx snap act = case qcFkDefer ctx of
  Just ref -> modifyIORef' ref (act :)
  Nothing -> act snap

rootRun :: IO FkRun
rootRun = FkRun 0 <$> newIORef []

-- | The child side (§6.4): each FK in name order whose local columns the statement assigned, over
-- every written row, against the statement's end state.
childCheck :: Snapshot -> Table -> [Int] -> [[Value]] -> IO ()
childCheck snap t assigned rows =
  forM_ (tblForeignKeys t) $ \fk -> when (any (`elem` assigned) (fkLocal fk)) $ do
    parent <- maybe (throwIO (sqlError "XX001" "foreign-key parent exists")) pure (lookupTable snap (fkParent fk))
    forM_ rows $ \row -> do
      let tup = childTuple fk row
      when (matchFullViolated fk tup) $ throwIO (fkInsertViolation (tblName t) (fkName fk))
      when (tupleComplete tup && not (parentHas parent fk tup)) $ throwIO (fkInsertViolation (tblName t) (fkName fk))

-- | Settle the deferred parent-side checks, in queue order, against the closure's final state.
flushRun :: QCtx -> FkRun -> Snapshot -> IO ()
flushRun ctx run snap = do
  queue <- reverse <$> readIORef (frQueue run)
  forM_ queue $ \d -> do
    let look n = maybe (throwIO (sqlError "XX001" "foreign-key table exists")) pure (lookupTable snap n)
    parent <- look (dParent d)
    child <- look (dChild d)
    let present = dUpdate d && parentHas parent (dFk d) (dTuple d)
    unless present $ do
      hit <- childReferences (qcMeter ctx) child parent (dFk d) (dTuple d)
      when hit $ throwIO (fkDeleteViolation (dParent d) (fkName (dFk d)) (dChild d))

referencedTuple :: ForeignKey -> [Value] -> [Value]
referencedTuple fk row = map (row !!) (fkReferenced fk)

-- | The parent side of a DELETE (§6.5–6.6): write actions first, by child table then FK name;
-- the NO ACTION / RESTRICT checks are queued for the end of the closure.
parentDeleted :: QCtx -> FkRun -> Snapshot -> Name -> [[Value]] -> IO Snapshot
parentDeleted ctx run snap0 pname rows = do
  let refs = referencers snap0 pname
  snap1 <- foldM (\snap (child0, fk) ->
      if fkOnDelete fk < 2 then pure snap else do
        let tuples = [tup | row <- rows, let tup = referencedTuple fk row, tupleComplete tup]
        if null tuples then pure snap else runAction ctx run snap (tblName child0) fk (fkOnDelete fk) False [(tup, tup) | tup <- tuples]) snap0 refs
  forM_ refs $ \(child, fk) -> when (fkOnDelete fk < 2) $
    forM_ rows $ \row -> do
      let tup = referencedTuple fk row
      when (tupleComplete tup) $ modifyIORef' (frQueue run) (Deferred pname (tblName child) fk tup False :)
  pure snap1

-- | The parent side of an UPDATE: only tuples that changed (in the parent's key space) matter.
parentUpdated :: QCtx -> FkRun -> Snapshot -> Name -> [([Value], [Value])] -> IO Snapshot
parentUpdated ctx run snap0 pname pairs = do
  let refs = referencers snap0 pname
  parent <- maybe (throwIO (sqlError "XX001" "foreign-key parent exists")) pure (lookupTable snap0 pname)
  let transitions fk =
        [ (o, n)
        | (old, new) <- pairs
        , let o = referencedTuple fk old
        , let n = referencedTuple fk new
        , tupleComplete o
        , not (tupleComplete n && tupleKey parent fk n == tupleKey parent fk o)
        ]
  snap1 <- foldM (\snap (child0, fk) ->
      if fkOnUpdate fk < 2 then pure snap else do
        let ts = transitions fk
        if null ts then pure snap else runAction ctx run snap (tblName child0) fk (fkOnUpdate fk) True ts) snap0 refs
  forM_ refs $ \(child, fk) -> when (fkOnUpdate fk < 2) $
    forM_ (transitions fk) $ \(o, _) -> modifyIORef' (frQueue run) (Deferred pname (tblName child) fk o True :)
  pure snap1

-- | One generated write action over a keyed target (§6.6): the distinct old tuples (and, for
-- ON UPDATE CASCADE, each one's new tuple), gathered through the FK's reverse path.
runAction :: QCtx -> FkRun -> Snapshot -> Name -> ForeignKey -> Int -> Bool -> [([Value], [Value])] -> IO Snapshot
runAction ctx run snap childName fk action isUpdate transitions = do
  when (frDepth run >= 256) $ throwIO (sqlError "54001" "referential action depth exceeds the maximum of 256")
  child <- maybe (throwIO (sqlError "XX001" "foreign-key child exists")) pure (lookupTable snap childName)
  parent <- maybe (throwIO (sqlError "XX001" "foreign-key parent exists")) pure (lookupTable snap (fkParent fk))
  let m = qcMeter ctx
      keyed = M.fromList (reverse [(k, n) | (o, n) <- transitions, Just k <- [tupleKey parent fk o]])
      firsts = M.elems (M.fromList (reverse [(k, o) | (o, _) <- transitions, Just k <- [tupleKey parent fk o]]))
      run' = run {frDepth = frDepth run + 1}
      source visit = do
        entries <- keyedGather m child fk firsts
        forM_ entries $ \e -> do
          chargeN m costStorageRowRead
          guard m
          vals <- tableRowValues child e
          let ct = childTuple fk vals
          when (tupleComplete ct && maybe False (`M.member` keyed) (tupleKey parent fk ct)) $ visit e vals
      cols = tblColumns child
  case action of
    2 | not isUpdate -> deleteCore ctx run' snap child (\k -> source (\e vals -> k (e, vals) vals)) Nothing
    _ -> do
      frame <- newFrame
      r <- newResolver (qcArgs ctx) [] frame Nothing (queryHooks ctx) (Just m)
      defaults <- if action == 4 then forM (fkLocal fk) $ \l -> (,) l <$> defaultExpr r (cols !! l) else pure []
      -- the mapped parent value enters the child column through assignment coercion (§6.6)
      cframe <- newFrame
      let pTypes = [colType (tblColumns parent !! o) | o <- fkReferenced fk]
      cr <- newResolver (qcArgs ctx) [binding [] ("fk" ++ show j) ty | (j, ty) <- zip [0 :: Int ..] pTypes] cframe Nothing (queryHooks ctx) (Just m)
      casts <- if action == 2
        then forM (zip3 [0 :: Int ..] (fkLocal fk) pTypes) $ \(j, l, pt) ->
          if tKind pt == tKind (colType (cols !! l))
            then (\e -> (l, \_ -> exRun e m)) <$> resolveAssignment cr (ColName ["fk" ++ show j]) (colType (cols !! l))
            else pure (l, \v -> castValue (Just m) v (colType (cols !! l)))
        else pure []
      let compute vals = case action of
            2 -> do
              let newTup = fromMaybe [] (tupleKey parent fk (childTuple fk vals) >>= (`M.lookup` keyed))
              setFrame cframe newTup
              forM (zip casts newTup) $ \((l, f), v) -> (,) l <$> f v
            3 -> pure [(l, nullOf (colType (cols !! l))) | l <- fkLocal fk]
            _ -> forM defaults $ \(l, e) -> (,) l <$> exRun e m
      updateCore ctx run' snap child source (fkLocal fk) compute (\_ -> pure ()) Nothing

_unused :: (Int64, Maybe Int)
_unused = (0, find (const True) [])

-- | INSERT … SELECT item adaptation (grammar.md §24): in a plain select list, a bare parameter is
-- typed as its target column and a bare string literal is read by a uuid / bytea / date /
-- timestamp(tz) / interval target's input function per row.
adaptInsertItems :: [SqlType] -> Statement -> Statement
adaptInsertItems targets st = case st of
  SWith rec ctes body -> SWith rec ctes (adaptInsertItems targets body)
  SSelect sel
    | not (selDistinct sel) && null (selDistinctOn sel) ->
        SSelect sel {selItems = [adapt k it t | (k, (it, t)) <- zip [1 :: Int ..] (zip (selItems sel) (map Just targets ++ repeat Nothing))]}
      where
        keyed k it = any (named k it) (map oExpr (selOrder sel) ++ selGroup sel)
        named k it ex = case ex of
          Lit LInteger n -> n == show k
          ColName [n] -> Just n == itemAlias it
          _ -> False
        adapt k it mt = case (itemExpr it, mt) of
          (Param _, Just t) | not (keyed k it) -> it {itemExpr = Cast (itemExpr it) (typeNameFor t)}
          (Lit LString _, Just t)
            | not (keyed k it) && tKind t `elem` [KUuid, KBytea, KDate, KTimestamp, KTimestamptz, KTime, KInterval, KHost] ->
                it {itemExpr = Cast (itemExpr it) (typeNameFor t)}
          _ -> it
  _ -> st

-- | A type name that resolves back to the type (precision / typmod dropped: the store applies it).
typeNameFor :: SqlType -> TypeName
typeNameFor t = case (tKind t, tElement t) of
  (KArray, Just et) -> (typeNameFor et) {tnDims = 1}
  _ -> TypeName (typeName t) (-1) (-1) 0 0 []

-- Domains (domain.md) -----------------------------------------------------------------------------

-- | A domain's chain from itself down to the innermost domain (domain.md §3).
domainChain :: Snapshot -> Name -> [(Name, DomainDef)]
domainChain snap d = case M.lookup d (snTypes snap) >>= tDomainDef of
  Just def -> (d, def) : maybe [] (domainChain snap) (tDomain (ddBase def))
  Nothing -> []

-- | A domain CHECK expression validated as a table CHECK (domain.md §1); its source text.
domainCheckText :: QCtx -> SqlType -> Expr -> IO String
domainCheckText ctx base e0 = do
  let (txt, e) = case e0 of
        Stored s x -> (s, x)
        x -> ("", x)
  when (hasSubquery e) $ throwIO (featureNotSupported "cannot use subquery in check constraint")
  forM_ (paramsIn e) $ \i -> throwIO (sqlError "42P02" ("there is no parameter $" ++ show i))
  frame <- newFrame
  r <- newResolver [] [binding [] "value" (stripDomain base)] frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  ce <- resolve r e (Just tBool)
  when (exType ce /= tBool) $ throwIO (typeMismatch "argument of CHECK must be type boolean")
  hosts <- readIORef (rHostCalls r)
  when (hosts > 0) $ throwIO (featureNotSupported "a host function in a domain check is not supported")
  pure txt

-- | A domain DEFAULT validated as a column expression default (domain.md §1); its source text.
domainDefaultText :: QCtx -> SqlType -> Expr -> IO String
domainDefaultText ctx base e = do
  frame <- newFrame
  r <- newResolver [] [] frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  _ <- columnDefault r e (stripDomain base)
  hosts <- readIORef (rHostCalls r)
  when (hosts > 0) $ throwIO (featureNotSupported "a host function in a domain default is not supported")
  pure (case e of Stored s _ -> s; _ -> "")

createDomain :: QCtx -> Snapshot -> Name -> TypeName -> [Maybe Name] -> [Constraint] -> IO Snapshot
createDomain ctx snap name tn colls cons = do
  when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("type name \"" ++ name ++ "\" is reserved"))
  let builtin = either (const False) (const True) (namedType name)
  when (M.member name (snTypes snap) || builtin) $ throwIO (sqlError "42710" ("type \"" ++ name ++ "\" already exists"))
  when (tnName tn `elem` ["serial", "bigserial", "smallserial", "serial2", "serial4", "serial8"]) $
    throwIO (sqlError "42704" ("type \"" ++ tnName tn ++ "\" does not exist"))
  frame <- newFrame
  r <- newResolver [] [] frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  base <- resolveType r tn
  let plain = stripDomain base
      nns = [c | c <- cons, conKind c == "not_null"]
      nulls = [c | c <- cons, conKind c == "null"]
      defs = [e | c <- cons, conKind c == "default", Just e <- [conExpr c]]
      inherited = tDomain base >>= \b -> lookup b (domainChain snap b)
  when (length nns > 1) $ throwIO (sqlError "42P17" "redundant NOT NULL constraint definition")
  when (not (null nns) && not (null nulls)) $ throwIO (syntaxError "conflicting NULL/NOT NULL constraints")
  when (length defs > 1) $ throwIO (syntaxError "multiple default expressions")
  when (length colls > 1) $ throwIO (syntaxError "multiple COLLATE clauses not allowed")
  coll <- case catMaybes colls of
    c : _ -> do
      unless (collatable plain) $ throwIO (typeMismatch ("collations are not supported by type " ++ typeName plain))
      either throwIO (\_ -> pure ()) (envCollationM (qcMeter ctx) c)
      pure (Just c)
    [] -> pure (inherited >>= ddCollation)
  dflt <- case defs of
    e : _ -> Just <$> domainDefaultText ctx base e
    [] -> pure (inherited >>= ddDefault)
  let nnName = case nns of
        c : _ -> Just (fromMaybe (name ++ "_not_null") (conName c))
        [] -> Nothing
  checks <-
    foldM
      ( \acc c -> do
          txt <- domainCheckText ctx base (fromMaybe (ColName ["value"]) (conExpr c))
          let taken = maybeToList nnName ++ [n | (n, _, _) <- acc]
          n <- case conName c of
            Just n -> do
              when (n `elem` taken) $ throwIO (sqlError "42710" ("constraint \"" ++ n ++ "\" for domain \"" ++ name ++ "\" already exists"))
              pure n
            Nothing -> pure (head [cand | s <- [0 :: Int ..], let cand = objectName name Nothing ("check" ++ (if s == 0 then "" else show s)), cand `notElem` taken])
          pure (acc ++ [(n, txt, True)])
      )
      []
      [c | c <- cons, conKind c == "check"]
  let def = DomainDef {ddBase = base, ddNotNull = nnName, ddChecks = checks, ddDefault = dflt, ddCollation = coll}
  pure snap {snTypes = M.insert name tUnknown {tKind = KDomain, tName = Just name, tDomainDef = Just def} (snTypes snap)}

dropDomains :: Snapshot -> [Name] -> Bool -> Bool -> IO Snapshot
dropDomains snap names ifExists cascade = do
  forM_ names $ \n -> case M.lookup n (snTypes snap) of
    Just t | tKind t /= KDomain -> throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not a domain"))
    _ -> pure ()
  dropTypes snap names ifExists cascade

alterDomain :: QCtx -> Snapshot -> Name -> DomainAction -> IO Snapshot
alterDomain ctx snap d act = do
  (t, def) <- case M.lookup d (snTypes snap) of
    Nothing -> throwIO (sqlError "42704" ("type \"" ++ d ++ "\" does not exist"))
    Just t | Just def <- tDomainDef t -> pure (t, def)
    Just _ -> throwIO (sqlError "42809" (d ++ " is not a domain"))
  let base = ddBase def
      plain = stripDomain base
      put def' = pure snap {snTypes = M.insert d t {tDomainDef = Just def'} (snTypes snap)}
      checkNames = [n | (n, _, _) <- ddChecks def]
      names = maybeToList (ddNotNull def) ++ checkNames
      tables = M.elems (implicitTables snap)
      inChain d' = d `elem` map fst (domainChain snap d')
      usesD ty = maybe False inChain (tDomain ty) || inside ty
      inside ty = maybe False usesD (tElement ty) || any (usesD . fieldType) (tFields ty)
      refuse = forM_ [(tb, c) | tb <- tables, c <- tblColumns tb, inside (colType c)] $ \(tb, c) ->
        throwIO (featureNotSupported ("cannot alter type \"" ++ d ++ "\" because column \"" ++ displayName (tblName tb) ++ "." ++ colName c ++ "\" uses it"))
      directCols = [(tb, i, c) | tb <- tables, (i, c) <- zip [0 :: Int ..] (tblColumns tb), not (colVirtual c), Just d' <- [tDomain (colType c)], inChain d']
      scan test = forM_ directCols $ \(tb, i, c) -> forM_ (treeEntries (tblRows tb)) $ \e -> do
        vs <- tableRowValues tb e
        test tb c (vs !! i)
      scanNull = scan $ \tb c v -> when (isNull v) $
        throwIO (sqlError "23502" ("column \"" ++ colName c ++ "\" of table \"" ++ displayName (tblName tb) ++ "\" contains null values"))
      scanCheck txt = do
        run <- compileDomainCheck ctx 0 plain txt
        scan $ \tb c v -> do
          ok <- run (qcMeter ctx) v
          when (not (isNull ok) && not (boolOf ok)) $
            throwIO (sqlError "23514" ("column \"" ++ colName c ++ "\" of table \"" ++ displayName (tblName tb) ++ "\" contains values that violate the new constraint"))
      setNotNull nm
        | isJust (ddNotNull def) = pure snap
        | otherwise = refuse >> scanNull >> put def {ddNotNull = Just (fromMaybe (d ++ "_not_null") nm)}
      missing n = throwIO (sqlError "42704" ("constraint \"" ++ n ++ "\" of domain \"" ++ d ++ "\" does not exist"))
  case act of
    DaAddCheck cn e nv -> do
      txt <- domainCheckText ctx base e
      n <- case cn of
        Just n -> do
          when (n `elem` names) $ throwIO (sqlError "42710" ("constraint \"" ++ n ++ "\" for domain \"" ++ d ++ "\" already exists"))
          pure n
        Nothing -> pure (head [cand | s <- [0 :: Int ..], let cand = objectName d Nothing ("check" ++ (if s == 0 then "" else show s)), cand `notElem` names])
      unless nv $ refuse >> scanCheck txt
      put def {ddChecks = ddChecks def ++ [(n, txt, not nv)]}
    DaAddNotNull cn nv -> do
      when nv $ throwIO (featureNotSupported "NOT NULL constraints cannot be marked NOT VALID")
      setNotNull cn
    DaSetNotNull -> setNotNull Nothing
    DaDropNotNull -> put def {ddNotNull = Nothing}
    DaValidate n
      | Just n == ddNotNull def -> throwIO (sqlError "42809" ("constraint \"" ++ n ++ "\" of domain \"" ++ d ++ "\" is not a check constraint"))
      | otherwise -> case [c | c@(m, _, _) <- ddChecks def, m == n] of
          [] -> missing n
          (_, _, True) : _ -> pure snap
          (_, txt, False) : _ -> do
            refuse
            scanCheck txt
            put def {ddChecks = [if m == n then (m, x, True) else c | c@(m, x, _) <- ddChecks def]}
    DaDropConstraint ie n
      | Just n == ddNotNull def -> put def {ddNotNull = Nothing}
      | n `elem` checkNames -> put def {ddChecks = [c | c@(m, _, _) <- ddChecks def, m /= n]}
      | ie -> pure snap
      | otherwise -> missing n
    DaRenameConstraint a b -> do
      unless (a `elem` names) $ missing a
      when (b `elem` names) $ throwIO (sqlError "42710" ("constraint \"" ++ b ++ "\" for domain \"" ++ d ++ "\" already exists"))
      put def {ddNotNull = fmap (\m -> if m == a then b else m) (ddNotNull def), ddChecks = [(if m == a then b else m, x, v) | (m, x, v) <- ddChecks def]}
    DaSetDefault e -> do
      txt <- domainDefaultText ctx base e
      put def {ddDefault = Just txt}
    DaDropDefault -> put def {ddDefault = Nothing}
    DaRename new -> do
      let builtin = either (const False) (const True) (namedType new)
      when (M.member new (snTypes snap) || builtin) $ throwIO (sqlError "42710" ("type \"" ++ new ++ "\" already exists"))
      when (take 4 new == "jed_") $ throwIO (sqlError "42939" ("type name \"" ++ new ++ "\" is reserved"))
      when (any (\v -> (3, d) `elem` viewDeps v) (M.elems (snViews snap)) || not (null (typeExprUsers snap [] d))) $
        throwIO (featureNotSupported ("cannot rename type \"" ++ d ++ "\" because a view depends on it"))
      let ren ty =
            ty
              { tDomain = fmap (\x -> if x == d then new else x) (tDomain ty)
              , tElement = fmap ren (tElement ty)
              , tFields = [f {fieldType = ren (fieldType f)} | f <- tFields ty]
              , tDomainDef = fmap (\dd -> dd {ddBase = ren (ddBase dd)}) (tDomainDef ty)
              , tName = if tKind ty == KDomain && tName ty == Just d then Just new else tName ty
              }
          types' = M.fromList [(if k == d then new else k, ren ty) | (k, ty) <- M.toList (snTypes snap)]
          tables' = M.map (\tb -> tb {tblColumns = [c {colType = ren (colType c)} | c <- tblColumns tb]}) (snTables snap)
      pure snap {snTypes = types', snTables = tables'}

-- | Whether an expression names a type as a cast target or typed literal (composite.md §7).
exprNamesType :: Name -> Expr -> Bool
exprNamesType n e = case e of
  Cast _ tn | tnName tn == n -> True
  Stored _ x -> exprNamesType n x
  _ -> any (exprNamesType n) (children e)

-- | The stored expressions that name a type in a cast (composite.md §7, domain.md §6): table
-- CHECKs, defaults, generation expressions, index keys and predicates, and other domains' checks
-- and defaults (those the same statement drops excepted).
typeExprUsers :: Snapshot -> [Name] -> Name -> [String]
typeExprUsers snap skip n =
  ["table " ++ tblName t | t <- M.elems (snTables snap), any (exprNamesType n) (tableExprs t)]
    ++ [ "type " ++ k
       | (k, ty) <- M.toList (snTypes snap)
       , k `notElem` skip
       , k /= n
       , Just def <- [tDomainDef ty]
       , any (either (const False) (exprNamesType n) . parseExpression) ([x | (_, x, _) <- ddChecks def] ++ maybeToList (ddDefault def))
       ]
  where
    tableExprs t =
      map chkExpr (tblChecks t)
        ++ [e | c <- tblColumns t, Just (DefExpr _ e) <- [colDefault c]]
        ++ [e | c <- tblColumns t, Just (_, e) <- [colGenerated c]]
        ++ [e | ix <- tblIndexes t, k <- ixKeys ix, Just (_, e) <- [ikExpr k]]
        ++ [e | ix <- tblIndexes t, Just (_, e) <- [ixPredicate ix]]

-- Materialized views (materialized-views.md) ------------------------------------------------------

-- | The unpopulated gate (§4): the first unpopulated materialized view, in name byte order, that
-- the statement's plan reads.
unpopulatedGate :: Snapshot -> [(Int, Name)] -> IO ()
unpopulatedGate snap deps =
  case sortOn encode (nub [n | (1, n) <- deps, Just v <- [M.lookup n (snViews snap)], viewMaterialized v, not (viewPopulated v)]) of
    (n : _) -> throwIO (sqlError "55000" ("materialized view \"" ++ n ++ "\" has not been populated"))
    [] -> pure ()

createMatview :: QCtx -> Snapshot -> Statement -> IO (ExecResult, Snapshot)
createMatview ctx snap st = case st of
  SCreateMatview qn ine colNames body def withData -> do
    let name = last qn
    case qn of
      [q, _]
        | q == "temp" -> throwIO (featureNotSupported "materialized views cannot be temporary")
        | q `elem` snAttached snap -> throwIO (featureNotSupported "a materialized view in an attached database is not supported")
        | q /= "main" -> throwIO (undefinedTable ("database \"" ++ q ++ "\" is not attached"))
      _ -> pure ()
    when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("relation name \"" ++ name ++ "\" is reserved"))
    writeIORef (qcDeps ctx) []
    starLog <- newIORef []
    p <- planStatement ctx {qcStars = Just starLog, qcCtes = M.empty, qcOuter = Nothing} body
    when (writes body) $ throwIO (featureNotSupported "materialized views must not use data-modifying statements in WITH")
    -- a body has no parameters (42P02); bound values on DDL are 42601 (api.md §5)
    unless (null (qcArgs ctx)) $ throwIO (sqlError "42601" ("bind message supplies " ++ show (length (qcArgs ctx)) ++ " parameters, but the statement requires 0"))
    use <- readIORef (mParamUse (qcMeter ctx))
    forM_ (M.lookupMin use) $ \(i, _) -> throwIO (sqlError "42P02" ("there is no parameter $" ++ show i))
    deps <- nub . reverse <$> readIORef (qcDeps ctx)
    let tempDep = or [case d of
                        (0, n) -> maybe False tblTemp (M.lookup n (snTables snap))
                        (1, n) -> maybe False (\w -> viewFlags w .&. 4 /= 0) (M.lookup n (snViews snap))
                        _ -> False
                     | d <- deps]
    when tempDep $ throwIO (featureNotSupported "materialized views must not use temporary tables or views")
    if relationTaken snap name
      then if ine then pure (ExecResult [] [] [], snap) else throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
      else do
        forM_ (zip (plNames p) (plColls p)) $ \(n, c) -> when (cConflict c) $ throwIO (sqlError "42P22" ("no collation was derived for column \"" ++ n ++ "\" with collatable type text"))
        when (length colNames > length (plNames p)) $ throwIO (syntaxError "too many column names were specified")
        let names = colNames ++ drop (length colNames) (plNames p)
        forM_ (zip [0 :: Int ..] names) $ \(i, n) -> when (n `elem` take i names) $ throwIO (sqlError "42701" ("column \"" ++ n ++ "\" specified more than once"))
        cols <- forM (zip3 names (plTypes p) (plColls p)) $ \(n, t0, c) -> do
          let t = if tKind t0 == KUnknown then tText else t0
          when (tKind t == KRecord) $ throwIO (sqlError "42P16" ("column \"" ++ n ++ "\" has pseudo-type record"))
          when (tKind t == KArray && fmap tKind (tElement t) == Just KRecord) $ throwIO (sqlError "42P16" ("column \"" ++ n ++ "\" has pseudo-type record[]"))
          storable t
          when (tKind t == KArray && fmap tKind (tElement t) `elem` [Just KArray, Just KRange]) $ throwIO (featureNotSupported ("column type " ++ typeName t ++ " is not supported"))
          pure (Column n t False Nothing 0 (fromMaybe "C" (cName c)) Nothing False)
        when (null cols) $ throwIO (featureNotSupported "materialized views must have at least one column")
        -- freeze `*` in the stored text (views.md §5)
        expansions <- readIORef starLog
        (definition, query) <- case freezeStars def expansions of
          Nothing -> pure (def, body)
          Just txt -> do
            q <- either throwIO pure (parseStatement txt)
            p2 <- (Just <$> planStatement ctx q) `catch` (\(_ :: SqlError) -> pure Nothing)
            case p2 of
              Just p2' | plNames p2' == plNames p && plTypes p2' == plTypes p -> pure (txt, q)
              _ -> throwIO (featureNotSupported "cannot freeze the view's * expansion: an expanded column is ambiguous")
        let t = Table name cols [] [] (emptyTree pageSizeDefault (tableCodec (map colType cols) [])) 0 [] [] [] M.empty False 0 0 M.empty
            v = View name [ViewColumn n Nothing | n <- names] definition query deps 0 0 True withData
            snap1 = (putTable t snap) {snViews = M.insert name v (snViews snap)}
        if not withData
          then pure (ExecResult [] [] [], snap1)
          else do
            unpopulatedGate snap deps
            snap2 <- fillMatview ctx snap1 name
            pure (ExecResult [] [] [], snap2)
  _ -> throwIO (featureNotSupported "statement is not implemented yet")

-- | The fill (§3.1): empty the table half, then run the stored body as `INSERT INTO mv <body>`.
fillMatview :: QCtx -> Snapshot -> Name -> IO Snapshot
fillMatview ctx snap name = do
  let v = snViews snap M.! name
  t <- maybe (throwIO (undefinedTable ("relation \"" ++ name ++ "\" does not exist"))) pure (lookupTable snap name)
  let rowsGone = treeSize (tblRows t) > 0
      t0 = t
        { tblRows = (tblRows t) {tRoot = Nothing, tCount = 0}
        , tblNextRowId = 0
        , tblIndexes = [ix {ixTree = (ixTree ix) {tRoot = Nothing, tCount = 0}, ixGistTree = Nothing, ixGistImage = Nothing} | ix <- tblIndexes t]
        , tblStats = if rowsGone then M.map (\f -> f {csStale = True}) (tblStats t) else tblStats t
        }
      -- the internal INSERT is the one writer of the table half: it runs with the view entry aside
      snapE = (putTable t0 snap) {snViews = M.delete name (snViews snap)}
  writeIORef (mAffected (qcMeter ctx)) 0
  (_, snapF) <- insert ctx {qcSnapshot = snapE, qcCtes = M.empty, qcOuter = Nothing} snapE (SInsert [name] [] [] (Just (viewQuery v)) False Nothing Nothing Nothing Nothing)
  writeIORef (mAffected (qcMeter ctx)) 0
  pure snapF {snViews = M.insert name v {viewPopulated = True} (snViews snapF)}

-- | REFRESH MATERIALIZED VIEW (§3.2).
refreshMatview :: QCtx -> Snapshot -> QName -> Bool -> Bool -> IO Snapshot
refreshMatview ctx snap qn conc withData = do
  let name = last qn
  case qn of
    [q, _]
      | q == "temp" -> throwIO (undefinedTable ("relation \"" ++ intercalate "." qn ++ "\" does not exist"))
      | q `elem` snAttached snap -> throwIO (featureNotSupported "a materialized view in an attached database is not supported")
      | q /= "main" -> throwIO (undefinedTable ("database \"" ++ q ++ "\" is not attached"))
    _ -> pure ()
  when (name `elem` catalogNames) $ throwIO (sqlError "42809" ("\"" ++ name ++ "\" is not a table or materialized view"))
  v <- case M.lookup name (snViews snap) of
    Just v | viewMaterialized v -> pure v
    _ | isJust (lookupTable snap name) -> throwIO (featureNotSupported ("\"" ++ name ++ "\" is not a materialized view"))
      | relationTaken snap name -> throwIO (sqlError "42809" ("\"" ++ name ++ "\" is not a table or materialized view"))
      | otherwise -> throwIO (undefinedTable ("relation \"" ++ name ++ "\" does not exist"))
  case viewQuery v of
    SUnparsed d -> throwIO (unparsedError d)
    _ -> pure ()
  when conc $ do
    unless (viewPopulated v) $ throwIO (featureNotSupported "CONCURRENTLY cannot be used when the materialized view is not populated")
    unless withData $ throwIO (syntaxError "CONCURRENTLY and WITH NO DATA options cannot be used together")
    let t = fromJust (lookupTable snap name)
        qualifies ix = ixUnique ix && ixKind ix == 0 && isNothing (ixPredicate ix) && all (isNothing . ikExpr) (ixKeys ix) && null (ixExclude ix)
    unless (any qualifies (tblIndexes t)) $ throwIO (sqlError "55000" ("cannot refresh materialized view \"" ++ name ++ "\" concurrently"))
  if not withData
    then do
      let t = fromJust (lookupTable snap name)
          rowsGone = treeSize (tblRows t) > 0
          t0 = t
            { tblRows = (tblRows t) {tRoot = Nothing, tCount = 0}
            , tblNextRowId = 0
            , tblIndexes = [ix {ixTree = (ixTree ix) {tRoot = Nothing, tCount = 0}, ixGistTree = Nothing, ixGistImage = Nothing} | ix <- tblIndexes t]
            , tblStats = if rowsGone then M.map (\f -> f {csStale = True}) (tblStats t) else tblStats t
            }
      pure (putTable t0 snap) {snViews = M.insert name v {viewPopulated = False} (snViews snap)}
    else do
      -- the body's own unpopulated references (planned now, against the current catalog)
      writeIORef (qcDeps ctx) []
      inits <- newIORef []
      _ <- unmetered (qcMeter ctx) (planStatement ctx {qcCtes = M.empty, qcOuter = Nothing, qcInits = inits} (viewQuery v))
      deps <- readIORef (qcDeps ctx)
      unpopulatedGate snap deps
      writeIORef (qcDeps ctx) []
      fillMatview ctx snap name

-- | DROP MATERIALIZED VIEW (§9).
dropMatviews :: Snapshot -> [QName] -> Bool -> Bool -> IO Snapshot
dropMatviews snap qns ifExists cascade = do
  drops0 <- fmap concat . forM qns $ \qn -> do
    let n = last qn
    if isMatview snap n
      then pure [n]
      else if relationTaken snap n || n `elem` catalogNames
        then throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not a materialized view"))
        else if ifExists then pure [] else throwIO (undefinedTable ("materialized view \"" ++ n ++ "\" does not exist"))
  dropViewClosure snap (nub drops0) cascade

-- | ALTER MATERIALIZED VIEW … RENAME (§9).
alterMatview :: QCtx -> Snapshot -> QName -> Bool -> [AlterAction] -> IO Snapshot
alterMatview ctx snap qn ifExists actions = do
  let name = last qn
  if isMatview snap name
    then do
      forM_ actions $ \a -> unless (aaAction a `elem` ["rename_table", "rename_column"]) $
        throwIO (featureNotSupported "ALTER MATERIALIZED VIEW action is not supported")
      alterTable ctx snap name ifExists actions False
    else if relationTaken snap name
      then throwIO (sqlError "42809" ("\"" ++ name ++ "\" is not a materialized view"))
      else if ifExists then pure snap else throwIO (undefinedTable ("relation \"" ++ name ++ "\" does not exist"))

-- | A type name in the canonical token rendering stored expression text uses.
typeNameText :: TypeName -> String
typeNameText tn =
  tnName tn
    ++ (if tnPrecision tn >= 0 then " ( " ++ show (tnPrecision tn) ++ (if tnScale tn > 0 || (tnScale tn == 0 && tnName tn `elem` ["numeric", "decimal"] && False) then " , " ++ show (tnScale tn) else if tnScale tn /= 0 && tnScale tn /= -1 then " , " ++ show (tnScale tn) else "") ++ " )" else "")
    ++ concat (replicate (tnDims tn) " [ ]")

-- | A name the environment's host registry holds as a type (host-types.md §2).
hostNamed :: Meter -> Name -> Bool
hostNamed m n = isJust (hostTypeNamed (envHost (mEnv m)) n)
