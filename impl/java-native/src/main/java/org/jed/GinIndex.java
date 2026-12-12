package org.jed;

import java.io.IOException;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.TreeSet;
import org.jed.storage.GinPostingRuns;
import org.jed.storage.PersistentTree;

/** GIN operator-class terms and bounded build/maintenance above ordinary key-only trees. */
final class GinIndex {
    private GinIndex() {}
    static GistIndex.Binding binding(SqlType type) {
        if (!type.isHost() || type.hostType().gin == null) return null;
        var host = type.hostType();
        return new GistIndex.Binding(host.gin.name(), host.componentId(), host.version());
    }
    static boolean current(Engine.Index index) {
        return index.keys().stream().allMatch(key -> java.util.Objects.equals(binding(key.type()), key.opclass()));
    }
    static void validateType(SqlType type) {
        if (type.isHost()) {
            type.hostType().requireAvailable();
            if (type.hostType().gin != null) return;
            if (type.hostType().codec() == SqlType.JSONB) throw new SqlException("0A000", "no GIN class for host JSONB");
        }
        if(type.kind()==SqlType.Kind.JSONB)return;
        if(type.kind()!=SqlType.Kind.ARRAY)throw new SqlException("42704","type has no GIN operator class: "+type);
        SqlType element=type.element();
        // json has no equality, so array containment cannot compare its elements (PostgreSQL's 42883).
        if(element.kind()==SqlType.Kind.JSON)throw new SqlException("42883","could not identify a comparison function for type json");
        // A host element of any class (host-types.md §4); a non-comparable one has no equality.
        if(element.kind()==SqlType.Kind.HOST){ if(!HostTypes.comparable(element))throw new SqlException("42883","could not identify an equality operator for type "+element);return; }
        boolean admitted=switch(element.kind()) {
            case I16,I32,I64,BOOLEAN,UUID,DATE,TIME,TIMESTAMP,TIMESTAMPTZ,F32,F64,INTERVAL,TEXT,BPCHAR,BYTEA,DECIMAL,JSONB,ENUM -> true;
            // A keyable composite: every field, recursively, a key type (gin.md §3/§4.6).
            case COMPOSITE -> keyable(element);
            default -> false;
        };
        if(!admitted)throw new SqlException("0A000","array element type has no supported GIN operator class: "+element);
    }
    /** The composite key gate (composite.md §6): no jsonb, json, or array-of-composite field. */
    private static boolean keyable(SqlType type) {
        return switch(type.kind()) {
            case COMPOSITE -> type.fields().stream().allMatch(field->keyable(field.type()));
            case ARRAY -> type.element().kind()!=SqlType.Kind.COMPOSITE && keyable(type.element());
            case JSON,JSONB,JSONPATH,UNKNOWN,RECORD -> false;
            default -> true;
        };
    }
    static Engine.Index definition(SqlParser.CreateIndex syntax,Engine.Table table,Engine.Snapshot snapshot,QueryEnvironment environment,Database database) {
        List<Engine.IndexKey>keys=new ArrayList<>();List<String>parts=new ArrayList<>();
        for(var key:syntax.keys()) {
            var expression=DefaultExpression.unwrap(key.expression());
            if(!(expression instanceof SqlParser.Name name))throw new SqlException("0A000","GIN expression key is not supported");
            if(name.parts().size()!=1)throw new SqlException("42601","qualified index column");
            int column=table.column(name.parts().getLast());SqlType type=table.columns().get(column).type();validateType(type);
            String opclass=type.isHost()?type.hostType().gin.name():type.kind()==SqlType.Kind.JSONB?"jsonb_ops":"array_ops";
            if(key.opclass()!=null && !key.opclass().equals(opclass))throw new SqlException("42704","unknown GIN operator class: "+key.opclass());
            if(key.explicitDirection() || key.nullsFirst()!=null)throw new SqlException("0A000","GIN does not support key ordering options");
            keys.add(new Engine.IndexKey(column,null,type,false,false,"C",binding(type)));
            String part=table.columns().get(column).name(),candidate=part;for(int suffix=1;parts.contains(candidate);suffix++)candidate=part+suffix;parts.add(candidate);
        }
        if(syntax.unique())throw new SqlException("0A000","GIN does not support unique indexes");
        if(keys.size()>32)throw new SqlException("54011","cannot use more than 32 columns in an index");
        var predicate=(SqlParser.StoredExpression)syntax.where();
        if(predicate!=null) {
            var resolver=environment.resolver(table.bindings(null),new ScalarPlan.Frame()).persisted();
            Indexes.validateExpression(predicate,resolver);
            if (true && !HostDependencies.collect(predicate, resolver, true).isEmpty()) throw new SqlException("42P17", "index method cannot persist host dependencies");
            if(IndexDependencies.analyze(predicate,resolver).present())throw new SqlException("42P17","GIN predicate cannot persist timezone dependencies");
            if(resolver.resolve(predicate,SqlType.BOOLEAN).type()!=SqlType.BOOLEAN)throw SqlException.typeMismatch("index predicate must be boolean");
        }
        String name=syntax.name()==null?Sequences.autoName(snapshot,table.name(),String.join("_",parts),"idx"):syntax.name().parts().getLast();
        if(syntax.name() != null && name.startsWith("jed_"))throw new SqlException("42939","reserved index name");
        return new Engine.Index(name,keys,false,false,predicate,1,PersistentTree.empty(database.pageSize(),TableLeafCodec.index(),database.pageCodec()));
    }
    static List<byte[]> hostTerms(List<byte[]> raw) {
        var terms = new TreeSet<byte[]>(Arrays::compareUnsigned);
        for (byte[] term : raw) terms.add(escaped(cut(term)));
        return List.copyOf(terms);
    }
    static List<byte[]> terms(SqlValue value) {
        TreeSet<byte[]>terms=new TreeSet<>(Arrays::compareUnsigned);
        if(value.isNull())return List.of();
        if (value.type().isHost()) {
            byte[] body = value.type().hostStorageClass().bytesLane() ? value.hostBody() : Encoding.key(value);
            try { return hostTerms(value.type().hostType().gin.extractValue().terms(body)); }
            catch (SqlException error) { throw error; }
            catch (RuntimeException error) { throw new SqlException("38000", "host GIN value extraction failed"); }
        }
        if(value.type().kind()==SqlType.Kind.JSONB)json(value.asJsonb(),true,terms);
        else for(SqlValue element:value.asArray().elements())if(!element.isNull())terms.add(elementTerm(element));
        return List.copyOf(terms);
    }
    /** The array_ops category bytes (gin.md §4, format v64): GIN_CAT_NORM_KEY and GIN_CAT_EMPTY_ITEM. */
    static final byte CATEGORY_NORM_KEY=0x00,CATEGORY_EMPTY_ITEM=0x02;
    /** A row's posting prefixes in index order: [tag] ‖ (0x00 ‖ element | 0x02 empty item | jsonb term) — gin.md §4/§4.4. */
    static List<byte[]> postings(Engine.Index index,List<SqlValue>row) {
        List<byte[]>result=new ArrayList<>();boolean tagged=index.keys().size()>1;
        for(int i=0;i<index.keys().size();i++) {
            SqlValue value=row.get(index.keys().get(i).column());boolean array=index.keys().get(i).type().kind()==SqlType.Kind.ARRAY;
            if(array && !value.isNull() && value.asArray().elements().isEmpty()){result.add(emptyItem(tagged,i));continue;}
            for(byte[]term:terms(value))result.add(prefix(tagged,i,array,term));
        }
        return result;
    }
    /** An opclass term's posting prefix: the column tag when tagged, then array_ops' category byte, then the term. */
    static byte[] prefix(boolean tagged,int tag,boolean array,byte[]term) {
        int head=(tagged?1:0)+(array?1:0);byte[]bytes=new byte[head+term.length];
        if(tagged)bytes[0]=(byte)tag;
        if(array)bytes[head-1]=CATEGORY_NORM_KEY;
        System.arraycopy(term,0,bytes,head,term.length);return bytes;
    }
    static byte[] emptyItem(boolean tagged,int tag){return tagged?new byte[]{(byte)tag,CATEGORY_EMPTY_ITEM}:new byte[]{CATEGORY_EMPTY_ITEM};}
    static byte[] elementTerm(SqlValue value) {
        return switch(value.type().kind()) {
            case TEXT -> escaped(cut(SqlText.encode(value.asText())));
            case BPCHAR -> escaped(cut(SqlText.encode(Bpchar.strip(value.asText()))));
            case BYTEA -> escaped(cut(value.asBytes()));
            // A host element terms as the built-in type of its class: a varbytes one as a bytea, over its key bytes.
            case HOST -> value.type().hostStorageClass().isVarbytes() ? escaped(cut(value.type().hostType().compareBytes(value.hostBody()))) : Encoding.key(value);
            // Composite and jsonb elements term by the first 128 bytes of their key (gin.md §4.6).
            case DECIMAL,COMPOSITE,JSONB,ENUM -> cut(Encoding.key(value));
            default -> Encoding.key(value);
        };
    }
    static byte[] jsonValueTerm(JsonNode value) {
        return switch(value.kind()) {
            case NULL -> new byte[]{2};
            case BOOLEAN -> new byte[]{3,(byte)(value.booleanValue()?1:0)};
            case NUMBER -> jsonBody(4,Encoding.key(SqlValue.ofDecimal(value.number())));
            case STRING -> jsonBody(5,SqlText.encode(value.string()));
            default -> throw new IllegalArgumentException("scalar JSON term required");
        };
    }
    static byte[] jsonTextTerm(String text) {return jsonBody(1,SqlText.encode(text));}
    private static byte[] cut(byte[]bytes){return bytes.length<=128?bytes:Arrays.copyOf(bytes,128);}
    private static byte[] escaped(byte[]bytes){Encoding.Sink out=new Encoding.Sink();for(byte b:bytes){out.u8(b&255);if(b==0)out.u8(255);}out.u8(0);out.u8(1);return out.bytes();}
    private static byte[] jsonBody(int flag,byte[]bytes){Encoding.Sink out=new Encoding.Sink();out.u8(flag|(bytes.length>128?16:0));out.raw(escaped(cut(bytes)));return out.bytes();}
    private static void json(JsonNode value,boolean arrayElement,TreeSet<byte[]>terms) {
        switch(value.kind()) {
            case NULL -> terms.add(new byte[]{2});
            case BOOLEAN -> terms.add(new byte[]{3,(byte)(value.booleanValue()?1:0)});
            case NUMBER -> terms.add(jsonBody(4,Encoding.key(SqlValue.ofDecimal(value.number()))));
            case STRING -> terms.add(jsonBody(arrayElement?1:5,SqlText.encode(value.string())));
            case ARRAY -> {for(JsonNode item:value.elements())json(item,true,terms);}
            case OBJECT -> {for(var member:value.members()){terms.add(jsonTextTerm(member.key()));json(member.value(),false,terms);}}
        }
    }
    static final class Evaluator {
        final Engine.Index index;final Indexes.Evaluator base;
        Evaluator(Engine.Index index,Engine.Table table,QueryEnvironment environment){this.index=index;base=new Indexes.Evaluator(index,table,environment);}
        List<byte[]> terms(List<SqlValue>row,CostMeter meter) {
            base.frame.values=row;
            return meter.unmetered(()->{
                if(base.predicate!=null){SqlValue accepted=base.predicate.run(meter);if(accepted.isNull()||!accepted.asBoolean())return List.of();}
                return postings(index,row);
            });
        }
    }
    static Engine.Index build(Engine.Index index,Engine.Table table,SqlValue[]args,QueryEnvironment environment,Database database,long workMem)throws IOException {
        Evaluator evaluator=new Evaluator(index,table,environment);CostMeter meter=environment.meter();
        PersistentTree tree=PersistentTree.empty(database.pageSize(),TableLeafCodec.index(),database.pageCodec());
        try(ExternalSorter sorter=new ExternalSorter(List.of(SqlType.BYTEA,SqlType.BYTEA),workMem,database.scratchDirectory(),meter.memory(),(a,b)->{int c=Arrays.compareUnsigned(a.getFirst().asBytes(),b.getFirst().asBytes());return c!=0?c:Arrays.compareUnsigned(a.get(1).asBytes(),b.get(1).asBytes());});
            TableScan scan=new TableScan(table,null,table.columns().stream().map(Engine.Column::name).toList(),null,args,meter,evaluator.base.touched,environment)) {
            PersistentTree.Entry entry;
            while((entry=scan.next())!=null){meter.charge(Costs.STORAGE_ROW_READ);meter.guard();for(byte[]term:evaluator.terms(Encoding.row(entry,table.types()),meter))sorter.append(List.of(SqlValue.ofBytes(term),SqlValue.ofBytes(entry.key())));}
            try(var cursor=sorter.finish()){List<SqlValue>row;while((row=cursor.next())!=null)tree=GinPostingRuns.insert(tree,row.getFirst().asBytes(),row.get(1).asBytes());}
        }
        return index.changed(tree);
    }
    static final class Changes implements AutoCloseable {
        private final Evaluator evaluator;private final RowSpool changes;private final CostMeter meter;
        Changes(Engine.Index index,Engine.Table table,QueryEnvironment environment,long workMem,Path scratch){evaluator=new Evaluator(index,table,environment);meter=environment.meter();changes=new RowSpool(List.of(SqlType.BYTEA,SqlType.BYTEA,SqlType.BYTEA),workMem,scratch,meter.memory());}
        void add(List<SqlValue>oldRow,byte[]oldKey,List<SqlValue>newRow,byte[]newKey) {
            List<byte[]>oldTerms=oldRow==null?List.of():evaluator.terms(oldRow,meter),newTerms=newRow==null?List.of():evaluator.terms(newRow,meter);int a=0,b=0;
            while(a<oldTerms.size()||b<newTerms.size()) {
                int compare=a==oldTerms.size()?1:b==newTerms.size()?-1:Arrays.compareUnsigned(oldTerms.get(a),newTerms.get(b));
                byte[]term=compare<=0?oldTerms.get(a):newTerms.get(b);
                if(compare!=0||!Arrays.equals(oldKey,newKey))changes.append(List.of(SqlValue.ofBytes(term),compare<=0?SqlValue.ofBytes(oldKey):SqlValue.nullValue(SqlType.BYTEA),compare>=0?SqlValue.ofBytes(newKey):SqlValue.nullValue(SqlType.BYTEA)));
                if(compare<=0)a++;if(compare>=0)b++;
            }
        }
        PersistentTree apply(PersistentTree tree)throws IOException {
            return apply(tree, false);
        }
        PersistentTree apply(PersistentTree tree,boolean pairedUpdates)throws IOException {
            // Non-key UPDATE removes and inserts each row's term differences before
            // visiting the next row. Both passes retain only one pending spool row.
            if(pairedUpdates)try(var removals=changes.cursor();var insertions=changes.cursor()) {
                List<SqlValue> old=removals.next(),fresh=insertions.next();
                while(old!=null) {
                    byte[] key=storageKey(old);
                    do {if(!old.get(1).isNull())tree=GinPostingRuns.remove(tree,old.getFirst().asBytes(),old.get(1).asBytes());old=removals.next();}
                    while(old!=null&&Arrays.equals(key,storageKey(old)));
                    do {if(!fresh.get(2).isNull())tree=GinPostingRuns.insert(tree,fresh.getFirst().asBytes(),fresh.get(2).asBytes());fresh=insertions.next();}
                    while(fresh!=null&&Arrays.equals(key,storageKey(fresh)));
                }
                return tree;
            }
            return insert(remove(tree));
        }
        PersistentTree remove(PersistentTree tree)throws IOException {
            try(var cursor=changes.cursor()){List<SqlValue>row;while((row=cursor.next())!=null)if(!row.get(1).isNull())tree=GinPostingRuns.remove(tree,row.getFirst().asBytes(),row.get(1).asBytes());}
            return tree;
        }
        PersistentTree insert(PersistentTree tree)throws IOException {
            try(var cursor=changes.cursor()){List<SqlValue>row;while((row=cursor.next())!=null)if(!row.get(2).isNull())tree=GinPostingRuns.insert(tree,row.getFirst().asBytes(),row.get(2).asBytes());}
            return tree;
        }
        private static byte[] storageKey(List<SqlValue>row){return (row.get(1).isNull()?row.get(2):row.get(1)).asBytes();}
        public void close(){changes.close();}
    }
}
