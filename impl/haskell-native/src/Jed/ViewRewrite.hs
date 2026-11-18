-- | The token edits a rename or column drop makes to the views that depend on the changed relation
-- (spec/design/views.md §7). Each edit applies to the FROM items that bind the relation — never one
-- that binds a CTE of the same spelling — and the edited definition is re-rendered canonically and
-- re-parsed.
module Jed.ViewRewrite
  ( renameRelationIn
  , freezeColumnsIn
  , dropColumnEntryIn
  , rewriteDependents
  , freezeStars
  , renameIdentText
  ) where

import Control.Exception (throwIO)
import qualified Data.Map.Strict as M
import Jed.Ast
import Jed.Catalog
import Jed.Error
import Jed.Lexer
import Jed.Parser

-- | One edit at a token index.
data Edit = Replace Token | InsertAfter [Token] | Delete

word :: String -> Token
word w = Token TWord w 0

quoted :: Name -> Token
quoted n = Token TName n 0

sym :: String -> Token
sym s = Token TSym s 0

binds :: Name -> FromSpan -> Bool
binds rel sp = not (fsCte sp) && last (fsName sp) == rel && (length (fsName sp) == 1 || init (fsName sp) == ["main"])

-- | @ALTER … RENAME TO@: the name token of each binding item becomes @"new"@, with @as "old"@ inserted
-- when the item has no alias.
renameRelationIn :: Name -> Name -> [FromSpan] -> [(Int, Edit)]
renameRelationIn old new spans =
  concat
    [ (fsNameTok sp, Replace (quoted new)) : [(fsNameTok sp, InsertAfter [word "as", quoted old]) | fsAlias sp == Nothing]
    | sp <- spans
    , binds old sp
    ]

-- | @RENAME COLUMN@ at position @k@: each binding item gets an alias (its label) and a column alias
-- list covering positions 0..k, each entry the name it exposed before (@names@ are the relation's
-- pre-statement column names).
freezeColumnsIn :: Name -> Int -> [Name] -> [FromSpan] -> [(Int, Edit)]
freezeColumnsIn rel k names spans = concatMap one (filter (binds rel) spans)
  where
    one sp =
      let listed = fsListNames sp
          entry j = if j < length listed then listed !! j else names !! j
          aliasIns = [InsertAfter [word "as", quoted rel] | fsAlias sp == Nothing]
       in case fsList sp of
            Nothing ->
              let list = [sym "("] ++ commaSep [quoted (entry j) | j <- [0 .. k]] ++ [sym ")"]
               in [(fsAliasEnd sp - 1, e) | e <- aliasIns] ++ [(fsAliasEnd sp - 1, InsertAfter list)]
            Just (_, close)
              | length listed > k -> []
              | otherwise -> [(close - 1, InsertAfter (concat [[sym ",", quoted (entry j)] | j <- [length listed .. k]]))]
    commaSep ts = case ts of
      [] -> []
      (x : xs) -> x : concatMap (\t -> [sym ",", t]) xs

-- | @DROP COLUMN@ at position @k@: a binding item's alias list that reaches @k@ loses that entry
-- (and its separating comma); a one-entry list goes with its parentheses.
dropColumnEntryIn :: Name -> Int -> [FromSpan] -> [(Int, Edit)]
dropColumnEntryIn rel k spans = concatMap one (filter (binds rel) spans)
  where
    one sp = case fsList sp of
      Just (open, close)
        | length (fsListNames sp) > k ->
            let n = length (fsListNames sp)
                entryTok = open + 1 + 2 * k
             in if n == 1
                  then [(i, Delete) | i <- [open .. close]]
                  else [(entryTok, Delete), (if k < n - 1 then entryTok + 1 else entryTok - 1, Delete)]
      _ -> []

applyEdits :: [Token] -> [(Int, Edit)] -> [Token]
applyEdits toks edits = concat (zipWith one [0 ..] toks)
  where
    em = M.fromListWith (flip (++)) [(i, [e]) | (i, e) <- edits]
    one i t =
      let es = M.findWithDefault [] i em
          deleted = not (null [() | Delete <- es])
          base = case [r | Replace r <- es] of
            (r : _) -> r
            [] -> t
       in (if deleted then [] else [base]) ++ concat [ts | InsertAfter ts <- es]

-- | Rewrite every view depending on @dep@ with the edits @f@ computes from its spans.
rewriteDependents :: Snapshot -> (Int, Name) -> ([FromSpan] -> [(Int, Edit)]) -> IO Snapshot
rewriteDependents snap dep f = do
  views <- mapM one (M.elems (snViews snap))
  pure snap {snViews = M.fromList [(viewName v, v) | v <- views]}
  where
    one v
      | dep `notElem` viewDeps v = pure v
      | otherwise = case parseSpans (viewDefinition v) of
          Left _ -> pure v
          Right (_, toks, spans, _) -> do
            let edits = f spans
            if null edits
              then pure v
              else do
                let toks' = filter (\t -> tKind t /= TEnd) (applyEdits toks edits)
                    txt = renderTokens toks'
                st <- either throwIO pure (parseStatement txt)
                pure v {viewDefinition = txt, viewQuery = st}

-- | Replace each `*` / `rel.*` item of a definition with the explicit list the planner expanded it
-- to (views.md §5): @"label" . "column"@, or @"column"@ for a column with no label. Nothing when the
-- definition has no star.
freezeStars :: String -> [(Select, Int, [Item])] -> Maybe String
freezeStars def log0 = case parseSpans def of
  Left _ -> Nothing
  Right (_, toks, _, stars)
    | null stars -> Nothing
    | otherwise ->
        let (edits, _) = foldl pick ([], log0) stars
            pick (acc, logs) ss = case break (\(sl, k, _) -> sl == ssSelect ss && k == ssItem ss) logs of
              (before, (_, _, items) : after) -> (acc ++ [(ssFrom ss, ssTo ss, render items)], before ++ after)
              _ -> (acc, logs)
            render items = commaSep (map col items)
            col it = case itemExpr it of
              ColName [l, c] -> [quoted l, sym ".", quoted c]
              ColName [c] -> [quoted c]
              _ -> []
            commaSep xs = case xs of
              [] -> []
              (y : ys) -> y ++ concatMap (sym "," :) ys
            out = go 0 toks edits
            go _ [] _ = []
            go i (t : ts) es = case [e | e@(a, _, _) <- es, a == i] of
              ((_, b, rep) : _) -> rep ++ go b (drop (b - i - 1) ts) es
              [] -> t : go (i + 1) ts es
         in Just (renderTokens (filter (\t -> tKind t /= TEnd) out))

-- | A stored expression's text with every identifier token @old@ replaced by the quoted @new@
-- (alter.md §2.2: engine-substituted names are quoted identifiers).
renameIdentText :: Name -> Name -> String -> String
renameIdentText old new txt = case scan txt of
  Left _ -> txt
  Right toks ->
    let one t = if tKind t `elem` [TWord, TName] && tText t == old then quoted new else t
     in renderTokens (filter (\t -> tKind t /= TEnd) (map one toks))

_unusedVR :: SqlError
_unusedVR = sqlError "" ""
