package org.jed;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.TreeSet;
import org.jed.storage.GinPostingRuns;
import org.jed.storage.PersistentTree;

/** Constant GIN bounds, canonical posting gathers, and leaf-group skip-scan costs. */
final class GinAccess {
    /**
     * terms are posting prefixes; emptyItem marks a gather whose last term is the empty item (no term estimate);
     * multi marks a multi-arm bound whose arms use several GIN indexes or key columns (gin.md §6.3); columns
     * lists a combined multi-column bound's per-column bounds in key order (gin.md §4.4).
     */
    record Bound(Engine.Index index,List<byte[]>terms,boolean any,List<Bound> arms,boolean fullScan,SqlParser.Expr predicate,boolean emptyItem,boolean multi,List<Bound>columns) {
        Bound(Engine.Index index,List<byte[]>terms,boolean any,List<Bound>arms,boolean fullScan,SqlParser.Expr predicate,boolean emptyItem,boolean multi) { this(index,terms,any,arms,fullScan,predicate,emptyItem,multi,List.of()); }
        Bound(Engine.Index index,List<byte[]>terms,boolean any,List<Bound>arms,boolean fullScan,SqlParser.Expr predicate,boolean emptyItem) { this(index,terms,any,arms,fullScan,predicate,emptyItem,false); }
        Bound(Engine.Index index,List<byte[]>terms,boolean any,List<Bound>arms,boolean fullScan) { this(index,terms,any,arms,fullScan,null,false); }
        Bound withPredicate(SqlParser.Expr expression) { return new Bound(index,terms,any,arms,fullScan,expression,emptyItem,multi,columns); }
        Bound(Engine.Index index,List<byte[]>terms,boolean any,List<Bound>arms) { this(index,terms,any,arms,false); }
        Bound(Engine.Index index,List<byte[]>terms,boolean any) { this(index,terms,any,List.of()); }
        /** The distinct indexes a bound reads, in first-arm order. */
        List<Engine.Index> indexes() {
            List<Engine.Index> result=new ArrayList<>();result.add(index);
            for(Bound arm:arms)for(Engine.Index each:arm.indexes())if(result.stream().noneMatch(seen->seen.name().equals(each.name())))result.add(each);
            return result;
        }
        /** Its candidate identity and EXPLAIN name: the distinct index names joined by ", " (gin.md §6.3). */
        String name(){return String.join(", ",indexes().stream().map(Engine.Index::name).toList());}
    }
    private GinAccess() {}
    static Bound find(Engine.Table table,List<String>names,String alias,SqlParser.Expr predicate,ScalarPlan.Resolver constants,CostMeter meter) {
        return find(table,names,alias,predicate,constants,meter,false);
    }
    static Bound find(Engine.Table table,List<String>names,String alias,SqlParser.Expr predicate,ScalarPlan.Resolver constants,CostMeter meter,boolean knownOnly) {
        return find(table,names,alias,predicate,constants,meter,null,true,knownOnly);
    }
    private static Bound find(Engine.Table table,List<String>names,String alias,SqlParser.Expr predicate,ScalarPlan.Resolver constants,CostMeter meter,Integer onlyColumn,boolean disjunction,boolean knownOnly) {
        List<SqlParser.Expr>conjuncts=FilterRules.terms(predicate);
        for(Engine.Index index:table.indexes().stream().filter(value->value.kind()==1 && GinIndex.current(value) && StoredDefinitions.parsed(value)).sorted((a,b)->SqlText.compare(a.name(),b.name())).toList()) {
            if(onlyColumn==null && index.predicate()!=null && FilterRules.terms(index.predicate().expression()).stream().anyMatch(required->conjuncts.stream().noneMatch(required::equals)))continue;
            if(onlyColumn==null && index.keys().size()>1) {
                // Every key column, in key order, with an accelerable conjunct: one is the ordinary bound, two or
                // more one combined gather (gin.md §4.4, query.gin_multi_column_and).
                List<Bound>matched=new ArrayList<>();
                for(int k=0;k<index.keys().size();k++){Bound column=find(table.withIndexes(List.of(index)),names,alias,predicate,constants,meter,k,false,knownOnly);if(column!=null)matched.add(column);}
                if(matched.size()==1)return matched.getFirst();
                if(matched.size()>1)return combined(index,matched);
                continue;
            }
            for(int k=0;k<index.keys().size();k++) {
                if(onlyColumn!=null && onlyColumn!=k)continue;
                var key=index.keys().get(k);String name=names.get(key.column());
                for(var conjunct:conjuncts) {
                    boolean unknown=knownOnly && !GinEstimate.knownOperand(conjunct,names,alias);
                    if (key.type().isHost()) {
                        if (conjunct instanceof SqlParser.Binary op) {
                            Bound host = hostBound(index, k, name, alias, op, constants, meter, unknown);
                            if (host != null) return host;
                        }
                        continue;
                    }
                    String strategy=null;SqlParser.Expr operand=null;
                    if(conjunct instanceof SqlParser.Quantified quantified && quantified.operator().equals("=") && quantified.quantifier().equals("any") && quantified.query()==null && column(quantified.array(),name,alias) && key.type().kind()==SqlType.Kind.ARRAY){strategy="member";operand=quantified.subject();}
                    if(conjunct instanceof SqlParser.Binary binary) {
                        boolean array=key.type().kind()==SqlType.Kind.ARRAY;
                        if(column(binary.left(),name,alias) && (List.of("@>","&&","=","?","?|","?&","@?","@@").contains(binary.op()) || array && binary.op().equals("<@"))){strategy=binary.op();operand=binary.right();}
                        else if(column(binary.right(),name,alias) && (List.of("&&","=","<@").contains(binary.op()) || array && binary.op().equals("@>"))){strategy=binary.op().equals("<@")?"@>":binary.op().equals("@>")?"<@":binary.op();operand=binary.left();}
                    }
                    if(strategy==null)continue;
                    boolean json=key.type().kind()==SqlType.Kind.JSONB;
                    if(json && List.of("=","&&","member","<@").contains(strategy) ||!json && List.of("?","?|","?&","@?","@@").contains(strategy))continue;
                    SqlType expected=List.of("@?","@@").contains(strategy)?SqlType.JSONPATH:strategy.equals("member")?key.type().element():strategy.equals("?")?SqlType.TEXT:List.of("?|","?&").contains(strategy)?SqlType.array(SqlType.TEXT):key.type();
                    // An anonymous-record member resolves as itself: it keys only when its fields already match (gin.md §4.6).
                    if(strategy.equals("member") && expected.kind()==SqlType.Kind.COMPOSITE && DefaultExpression.unwrap(operand) instanceof SqlParser.RowConstructor)expected=null;
                    ScalarPlan.Expression expression;
                    long[]usage=constants.referenceUsage();
                    try {expression=constants.resolve(operand,expected);}catch(SqlException failure){if(List.of("42703","42P01").contains(failure.sqlState()))continue;throw failure;}
                    // A correlated (outer-column) or earlier-sibling operand is evaluable once per scan open when it reads no
                    // relation column of its own and holds no subquery, volatile call, clock read or host call (gin.md §6/§6.1).
                    boolean correlated=!expression.constant() && constants.outerOnlySince(usage);
                    if(!expression.constant() && !(operand instanceof SqlParser.Name) && !available(operand,constants))continue;
                    if(unknown) {
                        // Plan time: an operand read only at execution (a correlated outer column) estimates as an unknown value.
                        // So does any other constant the planner has not folded to a literal (a ROW(...)::type, a call), and one
                        // holding an uncorrelated subquery, which runs on first use, never at planning.
                        if(!correlated && !expression.constant())continue;
                        return new Bound(index,List.of(),List.of("&&","?|","<@").contains(strategy),List.of(),false).withPredicate(conjunct);
                    }
                    SqlValue value=meter.unmetered(()->expression.run(meter));boolean any=List.of("&&","?|","<@").contains(strategy);
                    if(List.of("@?","@@").contains(strategy) && !value.isNull()) {
                        GinJsonPath.Node extracted=GinJsonPath.extract(value.asJsonPath(),strategy.equals("@?"));
                        if(extracted==null)return new Bound(index,List.of(),false,List.of(),true).withPredicate(conjunct);return GinJsonPath.bound(index,k,extracted).withPredicate(conjunct);
                    }
                    List<byte[]>terms;
                    if(value.isNull())terms=List.of();
                    else if(json) {
                        if(strategy.equals("@>"))terms=GinIndex.terms(value);
                        else if(strategy.equals("?"))terms=List.of(GinIndex.jsonTextTerm(value.asText()));
                        else {TreeSet<byte[]>set=new TreeSet<>(Arrays::compareUnsigned);for(var element:value.asArray().elements())if(!element.isNull())set.add(GinIndex.jsonTextTerm(element.asText()));terms=List.copyOf(set);}
                        if(terms.isEmpty() && !any)return new Bound(index,List.of(),false,List.of(),true).withPredicate(conjunct);
                    } else {
                        TreeSet<byte[]>set=new TreeSet<>(Arrays::compareUnsigned);boolean impossible=false;
                        List<SqlValue>elements=strategy.equals("member")?List.of(value):value.asArray().elements();
                        for(SqlValue element:elements) {
                            if(element.isNull()){if(strategy.equals("@>"))impossible=true;continue;}
                            SqlValue converted;
                            if(key.type().element().kind()==SqlType.Kind.COMPOSITE && !element.type().equals(key.type().element())) {
                                // An anonymous record keys like a stored element only when every field already has the
                                // composite field's type; otherwise the full scan and the residual decide (gin.md §4.6).
                                converted=record(element,key.type().element());
                                if(converted==null)return new Bound(index,List.of(),false,List.of(),true).withPredicate(conjunct);
                            } else converted=convert(element,key.type().element());
                            if(converted==null){if(!any)impossible=true;continue;}set.add(GinIndex.elementTerm(converted));
                        }
                        terms=impossible?List.of():List.copyOf(set);
                        // <@ and = '{}' also gather the empty item (gin.md §2, format v64).
                        boolean empty=!value.isNull() && (strategy.equals("<@") || strategy.equals("=") && elements.isEmpty());
                        if(empty) {
                            boolean tagged=index.keys().size()>1;List<byte[]>prefixes=new ArrayList<>();
                            for(byte[]term:terms)prefixes.add(GinIndex.prefix(tagged,k,true,term));prefixes.add(GinIndex.emptyItem(tagged,k));
                            return new Bound(index,prefixes,any,List.of(),false,null,true).withPredicate(conjunct);
                        }
                        if(!impossible && terms.isEmpty() && !any && !strategy.equals("member"))return new Bound(index,List.of(),false,List.of(),true).withPredicate(conjunct);
                    }
                    boolean tagged=index.keys().size()>1;
                    if(tagged || !json){List<byte[]>prefixes=new ArrayList<>();for(byte[]term:terms)prefixes.add(GinIndex.prefix(tagged,k,!json,term));terms=prefixes;}
                    return new Bound(index,terms,any).withPredicate(conjunct);
                }
            }
        }
        if(disjunction)for(Engine.Index index:table.indexes().stream().filter(value->value.kind()==1 && GinIndex.current(value) && StoredDefinitions.parsed(value)).sorted((a,b)->SqlText.compare(a.name(),b.name())).toList()) {
            if(index.predicate()!=null && FilterRules.terms(index.predicate().expression()).stream().anyMatch(required->conjuncts.stream().noneMatch(required::equals)))continue;
            for(int k=0;k<index.keys().size();k++)for(var conjunct:conjuncts) {
                if(knownOnly && !GinEstimate.knownOperand(conjunct,names,alias))continue;
                List<SqlParser.Expr>branches=new ArrayList<>();
                if(conjunct instanceof SqlParser.Binary binary && binary.op().equals("or"))flattenOr(conjunct,branches);
                else if(conjunct instanceof SqlParser.In in && !in.negated() && in.query()==null && column(in.subject(),names.get(index.keys().get(k).column()),alias))for(var value:in.values())branches.add(new SqlParser.Binary("=",in.subject(),value));
                else continue;
                List<Bound>arms=new ArrayList<>();boolean usable=true;
                for(var branch:branches){Bound arm=find(table.withIndexes(List.of(index)),names,alias,branch,constants,meter,k,false,knownOnly);if(arm==null){usable=false;break;}arms.add(arm);}
                if(usable)return new Bound(index,List.of(),true,arms,arms.stream().anyMatch(Bound::fullScan)).withPredicate(conjunct);
            }
        }
        return null;
    }
    private static Bound hostBound(Engine.Index index, int k, String name, String alias, SqlParser.Binary op,
                                   ScalarPlan.Resolver constants, CostMeter meter, boolean unknown) {
        SqlType type = index.keys().get(k).type();
        boolean direct = column(op.left(), name, alias);
        if (!direct && !column(op.right(), name, alias)) return null;
        var registry = HostCasts.registry(constants);
        if (registry == null || !HostOperators.registered(op.op(), constants)) return null;
        ScalarPlan.Expression expression;
        try { expression = constants.resolve(op, null); }
        catch (SqlException error) { if (List.of("42703", "42P01", "42883", "42804").contains(error.sqlState())) return null; throw error; }
        if (!(expression.eval() instanceof HostFunctions.Call call) || !call.function.strict()
                || call.function.volatility() == HostFunction.Volatility.VOLATILE
                || call.arguments.get(direct ? 0 : 1).eval() instanceof HostCasts.CastEval) return null;
        HostGinOpclass gin = type.hostType().gin;
        var args = call.function.arguments();
        if (args.size() != 2 || !args.get(direct ? 0 : 1).equals(HostCasts.base(type))) return null;
        String symbol = op.op();
        if (!direct) {
            symbol = null;
            for (var operator : registry.operators) if (operator.function() == call.function && operator.symbol().equals(op.op())) symbol = operator.commutator();
            if (symbol == null) return null;
        }
        SqlType right = args.get(direct ? 1 : 0);
        if (!gin.operators().contains(new HostGinOpclass.Operator(symbol, TypeDirectory.name(right)))) return null;
        var operand = constants.resolve(direct ? op.right() : op.left(), right);
        if (!operand.constant()) return null;
        if (unknown) return new Bound(index, List.of(), false).withPredicate(op);
        SqlValue query = meter.unmetered(() -> operand.run(meter));
        if (query.isNull()) return new Bound(index, List.of(), false).withPredicate(op);
        if (!query.type().equals(right)) query = SqlCasts.cast(query, right, meter);
        try {
            var extracted = gin.extractQuery().query(symbol, query);
            var terms = GinIndex.hostTerms(extracted.terms());
            boolean any = extracted.mode() == HostGinOpclass.Mode.ANY;
            if (extracted.mode() == HostGinOpclass.Mode.EVERYTHING || !any && terms.isEmpty())
                return new Bound(index, List.of(), false, List.of(), true).withPredicate(op);
            if (index.keys().size() > 1) terms = terms.stream().map(term -> GinIndex.prefix(true, k, false, term)).toList();
            return new Bound(index, terms, any).withPredicate(op);
        } catch (SqlException error) { throw error; }
        catch (RuntimeException error) { throw new SqlException("38000", "host GIN query extraction failed"); }
    }
    /**
     * A combined multi-column bound (gin.md §4.4): a provably-empty column empties it, a full-scan fallback column
     * contributes no tree (every one falling back is the full scan), and the rest join under one AND normalized as
     * a term tree — every ALL-mode or one-term column's terms merge into one skip-scan, ANY columns are children.
     */
    private static Bound combined(Engine.Index index,List<Bound>columns) {
        SqlParser.Expr predicate=null;for(Bound column:columns)predicate=predicate==null?column.predicate():new SqlParser.Binary("and",predicate,column.predicate());
        TreeSet<byte[]>leaves=new TreeSet<>(Arrays::compareUnsigned);List<Bound>rest=new ArrayList<>();boolean empty=false,any=false;
        for(Bound column:columns) {
            if(column.fullScan())continue;
            any=true;
            if(column.terms().isEmpty() && column.arms().isEmpty()){empty=true;continue;}
            if(column.arms().isEmpty() && column.terms().size()==1 || !column.any()){leaves.addAll(column.terms());rest.addAll(column.arms());}
            else rest.add(column);
        }
        if(!any)return new Bound(index,List.of(),false,List.of(),true,predicate,false,false,columns);
        if(empty)return new Bound(index,List.of(),false,List.of(),false,predicate,false,false,columns);
        if(leaves.isEmpty() && rest.size()==1){Bound only=rest.getFirst();return new Bound(only.index(),only.terms(),only.any(),only.arms(),false,predicate,false,false,columns);}
        return new Bound(index,List.copyOf(leaves),false,List.copyOf(rest),false,predicate,false,false,columns);
    }
    /**
     * The multi-arm bound across GIN indexes and key columns (gin.md §6.3, query.gin_bitmap_or): the first OR
     * conjunct whose every disjunct resolves to the first (index in name order, key column in key order) that
     * serves it as a single bound. The caller inventories it only when the relation has no other GIN candidate.
     */
    static Bound multi(Engine.Table table,List<String>names,String alias,SqlParser.Expr predicate,ScalarPlan.Resolver constants,CostMeter meter,boolean knownOnly) {
        List<SqlParser.Expr>conjuncts=FilterRules.terms(predicate);
        List<Engine.Index>indexes=table.indexes().stream().filter(value->value.kind()==1 && GinIndex.current(value) && StoredDefinitions.parsed(value))
            .filter(index->index.predicate()==null || FilterRules.terms(index.predicate().expression()).stream().allMatch(required->conjuncts.stream().anyMatch(required::equals)))
            .sorted((a,b)->SqlText.compare(a.name(),b.name())).toList();
        if(indexes.isEmpty())return null;
        for(var conjunct:conjuncts) {
            if(!(conjunct instanceof SqlParser.Binary binary && binary.op().equals("or")))continue;
            if(knownOnly && !GinEstimate.knownOperand(conjunct,names,alias))continue;
            List<SqlParser.Expr>branches=new ArrayList<>();flattenOr(conjunct,branches);
            List<Bound>arms=new ArrayList<>();
            for(var branch:branches) {
                Bound arm=null;
                for(Engine.Index index:indexes){for(int k=0;k<index.keys().size()&&arm==null;k++)arm=find(table.withIndexes(List.of(index)),names,alias,branch,constants,meter,k,false,knownOnly);if(arm!=null)break;}
                if(arm==null){arms=null;break;}arms.add(arm);
            }
            if(arms!=null)return new Bound(arms.getFirst().index(),List.of(),true,arms,arms.stream().anyMatch(Bound::fullScan),conjunct,false,true);
        }
        return null;
    }
    /** Whether an expression holds a subquery. */
    static boolean subquery(SqlParser.Expr expression) {
        if(expression==null)return false;
        if(expression instanceof SqlParser.Subquery || expression instanceof SqlParser.Exists || expression instanceof SqlParser.In in && in.query()!=null
            || expression instanceof SqlParser.Quantified q && q.query()!=null || expression instanceof SqlParser.ArrayConstructor a && a.query()!=null)return true;
        for(SqlParser.Expr child:DefaultExpression.children(expression))if(subquery(child))return true;
        return false;
    }
    /** An operand with no subquery, volatile built-in, clock read, or host function call (gin.md §6). */
    static boolean available(SqlParser.Expr expression,ScalarPlan.Resolver constants) {
        if(expression==null)return true;
        if(expression instanceof SqlParser.Subquery || expression instanceof SqlParser.Exists || expression instanceof SqlParser.In in && in.query()!=null
            || expression instanceof SqlParser.Quantified q && q.query()!=null || expression instanceof SqlParser.ArrayConstructor a && a.query()!=null)return false;
        if(expression instanceof SqlParser.Call call) {
            if(call.name().equals("current_date"))return false;
            if(constants.hostFunctions().stream().anyMatch(function->function.name().equals(call.name())))return false;
            for(FunctionCatalog.Fact fact:FunctionCatalog.FACTS)if(fact.name().equals(call.name()) && fact.volatility().equals("volatile"))return false;
        }
        for(SqlParser.Expr child:DefaultExpression.children(expression))if(!available(child,constants))return false;
        return true;
    }
    private static void flattenOr(SqlParser.Expr expression,List<SqlParser.Expr>result){if(expression instanceof SqlParser.Binary binary && binary.op().equals("or")){flattenOr(binary.left(),result);flattenOr(binary.right(),result);}else result.add(expression);}
    private static SqlValue record(SqlValue value,SqlType target) {
        if(value.type().kind()!=SqlType.Kind.RECORD && value.type().kind()!=SqlType.Kind.COMPOSITE)return null;
        List<SqlValue>fields=value.asComposite();if(fields.size()!=target.fields().size())return null;
        List<SqlValue>result=new ArrayList<>();
        for(int i=0;i<fields.size();i++) {
            SqlValue field=fields.get(i);SqlType type=target.fields().get(i).type();
            if(field.isNull()){result.add(SqlValue.nullValue(type));continue;}
            if(field.type().kind()!=type.kind() && !(field.type().isInteger() && type.isInteger()))return null;
            if(type.kind()==SqlType.Kind.COMPOSITE){SqlValue nested=record(field,type);if(nested==null)return null;result.add(nested);continue;}
            if(!field.type().equals(type)) {
                // The same kind: an integer within the field's width, or a typmod-only difference.
                try{field=SqlCasts.cast(field,type);}catch(SqlException failure){return null;}
            }
            result.add(field);
        }
        return SqlValue.ofComposite(target,result);
    }
    private static SqlValue convert(SqlValue value,SqlType target) {
        if(value.type().equals(target))return value;
        if(target.kind()==SqlType.Kind.F32 && value.type().kind()==SqlType.Kind.F64 && !Double.isNaN(value.asFloat()) && (double)(float)value.asFloat()!=value.asFloat())return null;
        if(target.isInteger() && value.type().kind()==SqlType.Kind.DECIMAL && value.asDecimal().compareTo(value.asDecimal().truncate(0))!=0)return null;
        try{return SqlCasts.cast(value,target);}catch(SqlException failure){if(failure.sqlState().equals("22003"))return null;throw failure;}
    }
    private static boolean column(SqlParser.Expr expression,String name,String alias){return expression instanceof SqlParser.Name ref && ref.parts().getLast().equals(name) && (ref.parts().size()==1||ref.parts().size()==2&&ref.parts().getFirst().equals(alias));}
    private record Term(byte[]key,long span,long records,long bytes,boolean peeked) {}
    static final class Candidates implements AutoCloseable {
        private final CostMeter meter;private final TreeSet<byte[]>keys=new TreeSet<>(Arrays::compareUnsigned);private long retained;
        Candidates(CostMeter meter){this.meter=meter;}
        void add(byte[]key){if(keys.contains(key))return;long bytes=MemorySchedule.ROW+MemorySchedule.VALUE+key.length;meter.memory().reserve(bytes);retained+=bytes;keys.add(key);}
        void remove(byte[]key){if(keys.remove(key)){long bytes=MemorySchedule.ROW+MemorySchedule.VALUE+key.length;retained-=bytes;meter.memory().release(bytes);}}
        List<byte[]>keys(){return new ArrayList<>(keys);}
        public void close(){meter.memory().release(retained);retained=0;keys.clear();}
    }
    static Candidates gather(Bound bound,CostMeter meter)throws IOException {
        Candidates result=new Candidates(meter);PersistentTree tree=bound.index().entries();
        try {
            if(!bound.arms().isEmpty()) {
                boolean initialized=!bound.terms().isEmpty();
                if(initialized)try(Candidates leaves=gather(new Bound(bound.index(),bound.terms(),bound.any()),meter)){for(byte[]key:leaves.keys)result.add(key);}
                for(Bound arm:bound.arms()) {
                    if(initialized && !bound.any() && result.keys.isEmpty())break;
                    try(Candidates candidates=gather(arm,meter)) {
                        if(!initialized || bound.any())for(byte[]key:candidates.keys)result.add(key);
                        else for(byte[]key:result.keys())if(!candidates.keys.contains(key))result.remove(key);
                    }
                    initialized=true;
                }
                return result;
            }
            if(bound.terms().isEmpty())return result;
            // Bound terms are already posting prefixes (column tag, array_ops category byte — format v64).
            List<byte[]>prefixes=bound.terms();
            if(bound.any() || prefixes.size()==1) {
                for(byte[]term:prefixes){charge(meter,tree.rangePageCount(term,true,Indexes.after(term),false),Costs.PAGE_READ);read(tree,term,result,meter);}return result;
            }
            int height=tree.height();List<Term>terms=new ArrayList<>();
            for(byte[]term:prefixes) {
                long span=tree.rangePageCount(term,true,Indexes.after(term),false),records=Long.MAX_VALUE,bytes=Long.MAX_VALUE;boolean peeked=span==height;
                if(peeked){charge(meter,span,Costs.PAGE_READ);records=0;bytes=0;try(var cursor=tree.cursor(term,true,Indexes.after(term),false)){PersistentTree.Entry entry;while((entry=cursor.next())!=null){records++;bytes+=entry.key().length;}}}
                terms.add(new Term(term,span,records,bytes,peeked));
            }
            terms.sort((a,b)->{int c=Long.compare(a.span(),b.span());if(c==0)c=Long.compare(a.records(),b.records());if(c==0)c=Long.compare(a.bytes(),b.bytes());return c!=0?c:Arrays.compareUnsigned(a.key(),b.key());});
            Term driver=terms.getFirst();if(!driver.peeked())charge(meter,driver.span(),Costs.PAGE_READ);read(tree,driver.key(),result,meter);
            for(int termAt=1;termAt<terms.size()&&!result.keys.isEmpty();termAt++) {
                byte[]term=terms.get(termAt).key();List<byte[]>candidates=result.keys();int start=0;
                while(start<candidates.size()) {
                    int end=start;byte[]lower=join(term,candidates.get(start));
                    while(end+1<candidates.size() && tree.rangePageCount(lower,true,join(term,candidates.get(end+1)),true)==height)end++;
                    byte[]rangeEnd=join(term,candidates.get(end));
                    for(int i=start;i<=end;i++) {
                        byte[]key=candidates.get(i);PersistentTree.Entry run;
                        try(var cursor=tree.cursor(join(term,key),true,Indexes.after(term),false)){run=cursor.next();}
                        if(i==end && run!=null)rangeEnd=run.key();
                        charge(meter,1,Costs.GIN_ENTRY);
                        if(run==null || java.util.Collections.binarySearch(GinPostingRuns.decode(run.key(),term),key,Arrays::compareUnsigned)<0)result.remove(key);
                    }
                    charge(meter,tree.rangePageCount(lower,true,rangeEnd,true),Costs.PAGE_READ);start=end+1;
                }
            }
            return result;
        } catch(IOException|RuntimeException failure){result.close();throw failure;}
    }
    private static void read(PersistentTree tree,byte[]term,Candidates result,CostMeter meter)throws IOException{try(var cursor=new GinPostingRuns.Cursor(tree,term)){byte[]key;while((key=cursor.next())!=null){charge(meter,1,Costs.GIN_ENTRY);result.add(key);}}}
    private static void charge(CostMeter meter,long count,long cost){meter.charge(count*cost);meter.guard();}
    private static byte[]join(byte[]a,byte[]b){byte[]bytes=Arrays.copyOf(a,a.length+b.length);System.arraycopy(b,0,bytes,a.length,b.length);return bytes;}
}
