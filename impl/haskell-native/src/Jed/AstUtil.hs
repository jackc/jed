-- | Structural helpers over the parse tree shared by resolution and planning.
module Jed.AstUtil
  ( children
  , unwrap
  , isNullLit
  , isIntegerLit
  , isNumericLit
  , isAdaptable
  , literalOf
  , conjuncts
  , andExpr
  , outputName
  , substitute
  ) where

import Jed.Ast

unwrap :: Expr -> Expr
unwrap (Stored _ e) = e
unwrap e = e

children :: Expr -> [Expr]
children = \case
  Unary _ v -> [v]
  Binary _ l r -> [l, r]
  Cast v _ -> [v]
  Collate v _ -> [v]
  NamedArg _ v -> [v]
  JsonSql j -> jsContext j : map jpValue (jsPassing j) ++ concatMap (maybe [] (maybe [] pure . jbValue)) [jsOnEmpty j, jsOnError j]
  Extrema _ as -> as
  Call f -> fArgs f ++ map oExpr (fOrder f) ++ maybe [] pure (fFilter f)
  WindowCall f _ _ -> fArgs f ++ map oExpr (fOrder f) ++ maybe [] pure (fFilter f)
  Conditional i arms o -> maybe [] pure i ++ map fst arms ++ map snd arms ++ [o]
  In s vs _ _ -> s : vs
  Between s l h _ -> [s, l, h]
  Quantified _ s _ a _ -> s : maybe [] pure a
  ArrayCtor vs _ -> vs
  RowCtor vs -> vs
  Access b subs -> b : concat [maybe [] pure (subLo x) ++ maybe [] pure (subHi x) | x <- subs]
  Field b _ -> [b]
  Paren e -> [e]
  Stored _ e -> children e
  _ -> []

isNullLit :: Expr -> Bool
isNullLit (Lit LWord "null") = True
isNullLit (Stored _ e) = isNullLit e
isNullLit _ = False

isIntegerLit :: Expr -> Bool
isIntegerLit (Lit LInteger _) = True
isIntegerLit _ = False

isNumericLit :: Expr -> Bool
isNumericLit (Lit k _) = k == LInteger || k == LDecimal
isNumericLit _ = False

-- | A literal or parameter that adapts to a sibling operand's type (types.md §6).
isAdaptable :: Expr -> Bool
isAdaptable = \case
  Param _ -> True
  Lit k _ -> k == LString || k == LInteger || k == LDecimal
  _ -> False

literalOf :: Expr -> Maybe Expr
literalOf e = case unwrap e of
  l@(Lit _ _) -> Just l
  Unary "-" (Lit k t) | k == LInteger || k == LDecimal -> Just (Lit k ('-' : t))
  _ -> Nothing

conjuncts :: Expr -> [Expr]
conjuncts (Binary "and" a b) = conjuncts a ++ conjuncts b
conjuncts e = [e]

andExpr :: Maybe Expr -> Maybe Expr -> Maybe Expr
andExpr Nothing b = b
andExpr a Nothing = a
andExpr (Just a) (Just b) = Just (Binary "and" a b)

-- | Output column naming (grammar.md §8).
outputName :: Expr -> String
outputName = \case
  ColName ps -> last ps
  Call f -> fName f
  WindowCall f _ _ -> fName f
  Field _ (Just n) -> n
  Cast v _ -> outputName v
  Access b _ -> outputName b
  Extrema k _ -> k
  Stored _ e -> outputName e
  _ -> "?column?"

-- | Replace subtrees with synthetic column names.
substitute :: [(Expr, Expr)] -> Expr -> Expr
substitute table e = case lookup e table of
  Just r -> r
  Nothing -> case e of
    Unary op v -> Unary op (sub v)
    Binary op a b -> Binary op (sub a) (sub b)
    Cast v t -> Cast (sub v) t
    Collate v n -> Collate (sub v) n
    Call f -> Call f {fArgs = map sub (fArgs f)}
    Conditional i arms o -> Conditional (fmap sub i) [(sub c, sub r) | (c, r) <- arms] (sub o)
    Extrema k as -> Extrema k (map sub as)
    In s vs q n -> In (sub s) (map sub vs) q n
    Between s l h n -> Between (sub s) (sub l) (sub h) n
    ArrayCtor vs q -> ArrayCtor (map sub vs) q
    RowCtor vs -> RowCtor (map sub vs)
    Access b subs -> Access (sub b) [Subscript (fmap sub lo) (fmap sub hi) sl | Subscript lo hi sl <- subs]
    Field b n -> Field (sub b) n
    Stored t x -> Stored t (sub x)
    Quantified op s q a st -> Quantified op (sub s) q (fmap sub a) st
    NamedArg n x -> NamedArg n (sub x)
    Paren x -> Paren (sub x)
    JsonSql j ->
      JsonSql
        j
          { jsContext = sub (jsContext j)
          , jsPassing = [p {jpValue = sub (jpValue p)} | p <- jsPassing j]
          , jsOnEmpty = fmap (\b -> b {jbValue = fmap sub (jbValue b)}) (jsOnEmpty j)
          , jsOnError = fmap (\b -> b {jbValue = fmap sub (jbValue b)}) (jsOnError j)
          }
    _ -> e
  where
    sub = substitute table
