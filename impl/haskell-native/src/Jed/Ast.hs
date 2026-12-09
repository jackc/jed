-- | Parse tree for the shared grammar (spec/grammar/grammar.ebnf). Syntax only: names are folded
-- (bare words lowercased) or exact (quoted); nothing is resolved or evaluated here.
module Jed.Ast where

type Name = String

-- | A possibly database-qualified dotted name.
type QName = [Name]

data LitKind = LInteger | LDecimal | LString | LWord
  deriving (Eq, Show)

data TypeName = TypeName
  { tnName :: Name -- ^ canonical multi-word spelling ("double precision", "timestamptz", …)
  , tnPrecision :: Int -- ^ -1 when absent
  , tnScale :: Int -- ^ -1 when absent
  , tnDims :: Int -- ^ trailing [] dimensions
  , tnInterval :: Int -- ^ interval qualifier code (0 = none)
  , tnMods :: [Int] -- ^ the modifiers as written (a host type's typmod_in reads them)
  }
  deriving (Eq, Show)

plainType :: Name -> TypeName
plainType n = TypeName n (-1) (-1) 0 0 []

data Expr
  = Lit LitKind String -- ^ integer magnitude / decimal text / string body / true|false|null
  | ColName [Name] -- ^ 1..n part name
  | Param Int
  | Unary String Expr -- ^ "-", "+", "not", "is null", "is not null", "is true" …, "variadic"
  | Binary String Expr Expr
  | Cast Expr TypeName
  | Call FuncCall
  | WindowCall FuncCall (Maybe WindowSpec) (Maybe Name)
  | Conditional (Maybe Expr) [(Expr, Expr)] Expr
  | Extrema String [Expr] -- ^ greatest / least / nullif
  | Star [Name] -- ^ qualifier parts ([] = bare *)
  | Default
  | Subquery Statement
  | Exists Statement
  | In Expr [Expr] (Maybe Statement) Bool -- ^ subject, values, query, negated
  | Between Expr Expr Expr Bool
  | Quantified String Expr String (Maybe Expr) (Maybe Statement) -- ^ op, subject, any|all
  | ArrayCtor [Expr] (Maybe Statement)
  | RowCtor [Expr]
  | Access Expr [Subscript]
  | Field Expr (Maybe Name) -- ^ Nothing = .*
  | Collate Expr Name
  | NamedArg Name Expr
  | Paren Expr -- ^ a parenthesized expression (field-access base)
  | Stored String Expr -- ^ expression with its canonical source text (defaults, checks, keys)
  | Unparsed String -- ^ a stored definition this version cannot parse: using it is XX003, naming the object (unparsable-definitions.md)
  | JsonSql JsonSqlCall
  deriving (Eq, Show)

data Subscript = Subscript {subLo :: Maybe Expr, subHi :: Maybe Expr, subSlice :: Bool}
  deriving (Eq, Show)

data FuncCall = FuncCall
  { fName :: Name
  , fArgs :: [Expr]
  , fDistinct :: Bool
  , fStar :: Bool
  , fOrder :: [Order]
  , fFilter :: Maybe Expr
  , fWithinGroup :: Bool
  }
  deriving (Eq, Show)

call :: Name -> [Expr] -> Expr
call n as = Call (FuncCall n as False False [] Nothing False)

data JsonPassing = JsonPassing {jpName :: Name, jpValue :: Expr, jpFormat :: Bool, jpEncoding :: Maybe String}
  deriving (Eq, Show)

data JsonBehavior = JsonBehavior {jbKind :: String, jbValue :: Maybe Expr}
  deriving (Eq, Show)

data JsonSqlCall = JsonSqlCall
  { jsKind :: String
  , jsContext :: Expr
  , jsPath :: Maybe String
  , jsPassing :: [JsonPassing]
  , jsReturning :: Maybe TypeName
  , jsWrapper :: String
  , jsOmitQuotes :: Bool
  , jsOnEmpty :: Maybe JsonBehavior
  , jsOnError :: Maybe JsonBehavior
  , jsUnique :: Bool
  , jsContextFormat :: Bool
  }
  deriving (Eq, Show)

data WindowSpec = WindowSpec
  { wsBase :: Maybe Name
  , wsPartition :: [Expr]
  , wsOrder :: [Order]
  , wsFrame :: Maybe WindowFrame
  }
  deriving (Eq, Show)

data WindowFrame = WindowFrame {wfMode :: String, wfStart :: FrameBound, wfEnd :: FrameBound, wfExclude :: String}
  deriving (Eq, Show)

data FrameBound = FrameBound {fbKind :: String, fbOffset :: Maybe Expr}
  deriving (Eq, Show)

data Order = Order {oExpr :: Expr, oDesc :: Bool, oNullsFirst :: Maybe Bool}
  deriving (Eq, Show)

data Item = Item {itemExpr :: Expr, itemAlias :: Maybe Name}
  deriving (Eq, Show)

-- FROM ------------------------------------------------------------------------------------------

data From
  = FTable QName (Maybe Name) [Name]
  | FJoin From From String (Maybe Expr) [Name] Bool -- ^ kind inner/left/right/full/cross, on, using, natural
  | FDerived Statement (Maybe Name) [Name] Bool -- ^ lateral
  | FFunction FuncCall (Maybe Name) [Name] [ColumnDef] Bool
  | FGrouped From (Maybe Name) [Name]
  | FJsonTable JsonTable
  deriving (Eq, Show)

data JsonTable = JsonTable
  { jtContext :: Expr
  , jtPath :: String
  , jtPathName :: Maybe Name
  , jtPassing :: [JsonPassing]
  , jtColumns :: [JsonTableColumn]
  , jtAlias :: Maybe Name
  , jtAliases :: [Name]
  }
  deriving (Eq, Show)

data JsonTableColumn = JsonTableColumn
  { jcName :: Maybe Name
  , jcType :: Maybe TypeName
  , jcPath :: Maybe String
  , jcPathName :: Maybe Name
  , jcKind :: String -- ^ regular / exists / ordinality / nested
  , jcFormat :: Bool
  , jcWrapper :: String
  , jcOmitQuotes :: Bool
  , jcOnEmpty :: Maybe JsonBehavior
  , jcOnError :: Maybe JsonBehavior
  , jcChildren :: [JsonTableColumn]
  }
  deriving (Eq, Show)

-- Statements ------------------------------------------------------------------------------------

data Cte = Cte
  { cteName :: Name
  , cteColumns :: [Name]
  , cteMaterialized :: Maybe String -- ^ materialized / not_materialized
  , cteBody :: Statement
  , cteSearch :: Maybe (Bool, [Name], Name) -- ^ breadth?, by, set column
  , cteCycle :: Maybe ([Name], Name, Expr, Expr, Name)
  }
  deriving (Eq, Show)

data Select = Select
  { selItems :: [Item]
  , selWhere :: Maybe Expr
  , selOrder :: [Order]
  , selLimit :: Maybe Expr
  , selOffset :: Maybe Expr
  , selDistinct :: Bool
  , selFrom :: [From]
  , selGroup :: [Expr]
  , selHaving :: Maybe Expr
  , selDistinctOn :: [Expr]
  , selWindows :: [(Name, WindowSpec)]
  , selHasGroup :: Bool
  }
  deriving (Eq, Show)

-- | An ALTER DOMAIN form (domain.md §5).
data DomainAction
  = DaAddCheck (Maybe Name) Expr Bool -- ^ name, expression, NOT VALID
  | DaAddNotNull (Maybe Name) Bool
  | DaValidate Name
  | DaDropConstraint Bool Name
  | DaRenameConstraint Name Name
  | DaSetDefault Expr
  | DaDropDefault
  | DaSetNotNull
  | DaDropNotNull
  | DaRename Name
  deriving (Show, Eq)

data Constraint = Constraint
  { conKind :: String -- ^ primary_key unique not_null null default check foreign_key exclude
  , conName :: Maybe Name
  , conColumns :: [Name]
  , conExpr :: Maybe Expr
  , conReference :: Maybe QName
  , conRefColumns :: [Name]
  , conOnDelete :: String
  , conOnUpdate :: String
  , conMatchFull :: Bool
  , conMethod :: Maybe Name
  , conExclude :: [(Expr, String)]
  }
  deriving (Eq, Show)

emptyConstraint :: String -> Constraint
emptyConstraint k = Constraint k Nothing [] Nothing Nothing [] "no_action" "no_action" False Nothing []

data Identity = Identity {idAlways :: Bool, idSequenceName :: Maybe Name, idOptions :: [SeqOption]}
  deriving (Eq, Show)

data Generated = Generated {genExpr :: Expr, genStored :: Maybe Bool}
  deriving (Eq, Show)

data ColumnDef = ColumnDef
  { cdName :: Name
  , cdType :: TypeName
  , cdConstraints :: [Constraint]
  , cdIdentity :: Maybe Identity
  , cdCollation :: Maybe Name
  , cdGenerated :: Maybe Generated
  }
  deriving (Eq, Show)

data SeqOption = SeqOption {soName :: String, soValue :: Maybe Integer, soType :: Maybe TypeName}
  deriving (Eq, Show)

data Conflict = Conflict
  { cfColumns :: [(Expr, Maybe Name, Maybe Name, Bool)] -- ^ element (a column or an index-key expression), collation, opclass, ordered
  , cfConstraint :: Maybe Name
  , cfPredicate :: Maybe Expr
  , cfNothing :: Bool
  , cfAssignments :: [(Name, Expr)]
  , cfWhere :: Maybe Expr
  }
  deriving (Eq, Show)

data Returning = Returning {retItems :: [Item], retOld :: Name, retNew :: Name}
  deriving (Eq, Show)

data MergeWhen = MergeWhen
  { mwKind :: String -- ^ matched / source / target
  , mwCondition :: Maybe Expr
  , mwAction :: String -- ^ nothing / delete / update / insert
  , mwAssignments :: [(Name, Expr)]
  , mwColumns :: [Name]
  , mwValues :: [Expr]
  , mwDefaults :: Bool
  , mwOverriding :: Maybe String
  }
  deriving (Eq, Show)

data AlterAction = AlterAction
  { aaAction :: String
  , aaName :: Maybe Name
  , aaNewName :: Maybe Name
  , aaColumn :: Maybe ColumnDef
  , aaExpr :: Maybe Expr
  , aaType :: Maybe TypeName
  , aaConstraint :: Maybe Constraint
  , aaIfExists :: Bool
  , aaIdentity :: Maybe Identity
  , aaSeqOptions :: [SeqOption]
  , aaGenerated :: Maybe Bool
  }
  deriving (Eq, Show)

alterAction :: String -> AlterAction
alterAction a = AlterAction a Nothing Nothing Nothing Nothing Nothing Nothing False Nothing [] Nothing

data IndexKeyDef = IndexKeyDef
  { ikdExpr :: Expr -- ^ Stored text + expression
  , ikdDesc :: Bool
  , ikdNullsFirst :: Maybe Bool
  , ikdOpclass :: Maybe Name
  , ikdExplicitDirection :: Bool
  }
  deriving (Eq, Show)

data Statement
  = SSelect Select
  | SValues [[Expr]] [Order] (Maybe Expr) (Maybe Expr)
  | SSetOp Statement Statement String Bool -- ^ left right kind all
  | SQueryTail Statement [Order] (Maybe Expr) (Maybe Expr)
  | SWith Bool [Cte] Statement
  | SAnalyze QName [Name]
  | SExplain Statement Bool Bool Bool Bool -- ^ analyze verbose costs lane
  | SReindex String (Maybe QName) Bool
  | SCreateTable
      { ctName :: QName
      , ctTemp :: Bool
      , ctIfNotExists :: Bool
      , ctColumns :: [ColumnDef]
      , ctConstraints :: [Constraint]
      , ctQuery :: Maybe Statement
      , ctColumnNames :: [Name]
      , ctOnCommit :: Maybe String
      , ctWithData :: Bool
      }
  | SDropTable [QName] Bool Bool -- ^ names ifExists cascade
  | SCreateView
      { cvName :: QName
      , cvTemp :: Bool
      , cvReplace :: Bool
      , cvIfNotExists :: Bool
      , cvColumns :: [Name]
      , cvQuery :: Statement
      , cvDefinition :: String
      , cvCheckOption :: Int
      , cvOptions :: [(Name, String)]
      }
  | SDropView [QName] Bool Bool
  | SCreateMatview QName Bool [Name] Statement String Bool -- ^ name, IF NOT EXISTS, column names, body, definition, WITH DATA (materialized-views.md §1)
  | SRefreshMatview QName Bool Bool -- ^ name, CONCURRENTLY, WITH DATA
  | SDropMatview [QName] Bool Bool
  | SAlterMatview QName Bool [AlterAction] -- ^ ALTER MATERIALIZED VIEW … RENAME
  | SCreateSequence QName Bool [SeqOption]
  | SAlterSequence QName Bool (Maybe Name) [SeqOption]
  | SDropSequence [QName] Bool Bool
  | SCreateType QName [ColumnDef]
  | SDropType [QName] Bool Bool
  | SCreateEnum QName [String] -- ^ CREATE TYPE … AS ENUM (enum.md §1)
  | SCreateDomain QName TypeName [Maybe Name] [Constraint] -- ^ CREATE DOMAIN: name, base, COLLATE clauses, constraints and DEFAULT (domain.md §1)
  | SAlterDomain QName DomainAction
  | SDropDomain [QName] Bool Bool
  | SAlterTypeAddValue QName Bool String (Maybe (Bool, String)) -- ^ IF NOT EXISTS, new label, BEFORE (True) / AFTER the label
  | SInsert
      { insTable :: QName
      , insColumns :: [Name]
      , insRows :: [[Expr]]
      , insQuery :: Maybe Statement
      , insDefaults :: Bool
      , insReturning :: Maybe Returning
      , insOverriding :: Maybe String
      , insAlias :: Maybe Name
      , insConflict :: Maybe Conflict
      }
  | SUpdate
      { updTable :: QName
      , updAlias :: Maybe Name
      , updAssignments :: [(Name, Expr)]
      , updFrom :: [From]
      , updWhere :: Maybe Expr
      , updReturning :: Maybe Returning
      }
  | SDelete
      { delTable :: QName
      , delAlias :: Maybe Name
      , delUsing :: [From]
      , delWhere :: Maybe Expr
      , delReturning :: Maybe Returning
      }
  | SMerge
      { mrgTable :: QName
      , mrgAlias :: Maybe Name
      , mrgSource :: From
      , mrgOn :: Expr
      , mrgWhens :: [MergeWhen]
      , mrgReturning :: Maybe Returning
      }
  | STransaction String (Maybe Name) Bool -- ^ begin/commit/rollback/savepoint/release/rollback_to
  | SCreateIndex
      { ciName :: Maybe QName
      , ciTable :: QName
      , ciUnique :: Bool
      , ciIfNotExists :: Bool
      , ciMethod :: Name
      , ciKeys :: [IndexKeyDef]
      , ciWhere :: Maybe Expr
      }
  | SDropIndex [QName] Bool Bool
  | SUnparsed String -- ^ a stored view definition this version cannot parse (unparsable-definitions.md §3.1)
  | SAlterTable QName Bool [AlterAction] Bool -- ^ viewOnly
  deriving (Eq, Show)

isQueryStatement :: Statement -> Bool
isQueryStatement = \case
  SSelect {} -> True
  SValues {} -> True
  SSetOp {} -> True
  SQueryTail {} -> True
  SWith _ _ b -> isQueryStatement b
  _ -> False

isQueryOrDml :: Statement -> Bool
isQueryOrDml = \case
  SSelect {} -> True
  SValues {} -> True
  SSetOp {} -> True
  SQueryTail {} -> True
  SWith {} -> True
  SInsert {} -> True
  SUpdate {} -> True
  SDelete {} -> True
  SMerge {} -> True
  _ -> False
