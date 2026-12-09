-- | The EXPLAIN VERBOSE resolved-expression printer (spec/design/explain.md §5): zero-based column
-- slots (`#0`), `outer(level,index)`, one-based parameters, lowercase operator and function names,
-- canonical quoted constants, and full parentheses around compound operators. It prints the plan's
-- expressions after plan-time folding: a folded subtree prints as its literal.
module Jed.Verbose
  ( spell
  , spellLiteral
  , spellCall
  , spellBinary
  , quoteExplain
  , andChainSpell
  , filterSpell
  ) where

import Data.List (intercalate)
import Jed.Expr
import Jed.Render
import Jed.Types
import Jed.Value
import Jed.Zone (utcZone)

spell :: Expression -> String
spell e = case exFolded e of
  Just v | not (isColumnNode (exNode e)) -> spellLiteral v
  _ -> case exSpell e of
    Just s -> s
    Nothing -> case exNode e of
      NColumn i -> "#" ++ show i
      NParam i _ -> "$" ++ show i
      NConst -> maybe "?" spellLiteral (exFolded e)
      NAnd a b -> spellBinary "and" a b
      NOr a b -> spellBinary "or" a b
      NCompare op a b -> spellBinary op a b
      NChain xs -> andChainSpell xs
      NAdmitted "cast" [x] -> "cast(" ++ spell x ++ " as " ++ typeName (exType e) ++ ")"
      NAdmitted "neg" [x] -> "(-" ++ spell x ++ ")"
      NAdmitted "not" [x] -> "(not " ++ spell x ++ ")"
      NAdmitted "isnull" [x] -> "(" ++ spell x ++ " is null)"
      NAdmitted "isnotnull" [x] -> "(" ++ spell x ++ " is not null)"
      NAdmitted "distinct" [x, y] -> spellBinary "is distinct from" x y
      NAdmitted "notdistinct" [x, y] -> spellBinary "is not distinct from" x y
      NAdmitted "nullif" xs -> spellCall "nullif" xs
      NAdmitted "coalesce" xs -> spellCall "coalesce" xs
      NAdmitted "array" xs -> "array[" ++ intercalate ", " (map spell xs) ++ "]"
      -- array and range containment/overlap operators print as their kernel functions
      NCall n [x, y] | Just k <- containerOp n x y -> spellCall k [x, y]
      NCall n [x, y] | n `elem` binaryCalls -> spellBinary n x y
      -- `x op ANY (arr)` / `x op ALL (arr)` (planner.md, Go explain reQuantified)
      NCall n [x, y] | Just (op, q) <- quantified n -> spell x ++ " " ++ op ++ " " ++ q ++ "(" ++ spell y ++ ")"
      NCall n xs -> spellCall (callName n) xs
      NOuter x -> maybe "outer" id (exSpell x)
      -- an IN list spells as the left-deep OR chain of its comparisons (cost.md §7f)
      NIn x [] -> spell x ++ " in (…)"
      NIn _ cs -> foldl1 (\acc c -> "(" ++ acc ++ " or " ++ c ++ ")") (map spell cs)
      _ -> "<unprintable>"
  where
    isColumnNode n = case n of
      NColumn _ -> True
      _ -> False

quantified :: String -> Maybe (String, String)
quantified n = case [(take (length n - 3) n, q) | q <- ["any", "all"], drop (length n - 3) n == q, take (length n - 3) n `elem` ["=", "<>", "!=", "<", "<=", ">", ">="]] of
  (x : _) -> Just x
  [] -> Nothing

-- | Operators resolved as calls, printed infix.
binaryCalls :: [String]
binaryCalls = ["like", "not like", "ilike", "not ilike", "~", "~*", "!~", "!~*", "similar", "not similar", "@>", "<@", "&&", "->", "->>", "#>", "#>>", "?", "?|", "?&", "@?", "@@", "-", "#-", "||"]

-- | A function's kernel name where it differs from the spelling written (substring → substr).
callName :: String -> String
callName n = case n of
  _ | take 5 n == "host:" -> drop 5 n
  "substring" -> "substr"
  "position" -> "strpos"
  _ -> n

spellBinary :: String -> Expression -> Expression -> String
spellBinary op a b = "(" ++ spell a ++ " " ++ op ++ " " ++ spell b ++ ")"

spellCall :: String -> [Expression] -> String
spellCall n xs = n ++ "(" ++ intercalate ", " (map spell xs) ++ ")"

-- | A filter context's conjuncts as the left-deep AND.
-- | A filter / ON chain as EXPLAIN (VERBOSE) prints it (planner.md §3.0): an AND chain the cost
-- sort left in written order prints its written tree (kept as its spelling, a BETWEEN's two
-- comparisons nested); any other chain prints its conjuncts left-deep.
filterSpell :: [Expression] -> String
filterSpell [e] | NChain _ <- exNode e, Just s <- exSpell e = s
filterSpell es = andChainSpell (concatMap flat es)
  where
    flat x = case exNode x of
      NAnd l r -> flat l ++ flat r
      NChain cs -> concatMap flat cs
      _ -> [x]

andChainSpell :: [Expression] -> String
andChainSpell xs = case map spell xs of
  [] -> "true"
  (s : rest) -> foldl (\acc x -> "(" ++ acc ++ " and " ++ x ++ ")") s rest

spellLiteral :: Value -> String
spellLiteral v
  | isNull v = "NULL"
  | otherwise = case tKind (vType v) of
      k | k `elem` [KI16, KI32, KI64, KDecimal, KF32, KF64] -> renderValue utcZone v
      KBool -> if boolOf v then "true" else "false"
      _ -> quoteExplain (renderValue utcZone v)

quoteExplain :: String -> String
quoteExplain s = "'" ++ concatMap esc s ++ "'"
  where
    esc c = case c of
      '\\' -> "\\\\"
      '\'' -> "''"
      '\n' -> "\\n"
      '\r' -> "\\r"
      '\t' -> "\\t"
      _ -> [c]

-- | The kernel function an array or range operator prints as in EXPLAIN (VERBOSE).
containerOp :: String -> Expression -> Expression -> Maybe String
containerOp n x y
  | isArr x || isArr y = lookup n [("@>", "contains"), ("<@", "contained_by"), ("&&", "overlaps")]
  | isRng x && isRng y = lookup n [("@>", "contains"), ("<@", "contained_by"), ("&&", "overlaps"), ("<<", "before"), (">>", "after"), ("&<", "overleft"), ("&>", "overright"), ("-|-", "adjacent")]
  | isRng x = lookup n [("@>", "contains_elem")]
  | isRng y = lookup n [("<@", "elem_contained_by")]
  | otherwise = Nothing
  where
    isArr e = tKind (exType e) == KArray
    isRng e = tKind (exType e) == KRange
