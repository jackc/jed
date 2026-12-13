// Generated data from d2ba131fb81233097f52e990f197be703a02fb75.
// Regenerate only with mise run java-native:codegen.
package org.jed;

final class IntegrityFacts {
    private IntegrityFacts() {}
    static final String META_INVALID = "meta_invalid";
    static final String MANIFEST_PAGE_MISMATCH = "manifest_page_mismatch";
    static final String KEY_BLOCK_MISMATCH = "key_block_mismatch";
    static final String CATALOG_PAGE_CORRUPT = "catalog_page_corrupt";
    static final String CATALOG_MISMATCH = "catalog_mismatch";
    static final String SEQUENCE_OUT_OF_RANGE = "sequence_out_of_range";
    static final String PAGE_OUT_OF_RANGE = "page_out_of_range";
    static final String PAGE_REACHED_TWICE = "page_reached_twice";
    static final String PAGE_CORRUPT = "page_corrupt";
    static final String PAGE_TYPE_WRONG = "page_type_wrong";
    static final String TREE_DEPTH_UNEVEN = "tree_depth_uneven";
    static final String KEYS_UNORDERED = "keys_unordered";
    static final String SEPARATOR_VIOLATION = "separator_violation";
    static final String LEAF_NOT_CANONICAL = "leaf_not_canonical";
    static final String ROW_KEY_NOT_PRIMARY_KEY = "row_key_not_primary_key";
    static final String VALUE_UNDECODABLE = "value_undecodable";
    static final String OVERFLOW_CHAIN_CORRUPT = "overflow_chain_corrupt";
    static final String ROW_COUNT_MISMATCH = "row_count_mismatch";
    static final String GIST_BOUNDS_VIOLATION = "gist_bounds_violation";
    static final String LIVE_COUNT_MISMATCH = "live_count_mismatch";
    static final String FREE_LIST_CORRUPT = "free_list_corrupt";
    static final String FREE_PAGE_OUT_OF_RANGE = "free_page_out_of_range";
    static final String FREE_PAGE_DUPLICATE = "free_page_duplicate";
    static final String FREE_PAGE_LIVE = "free_page_live";
    static final String FREE_PAGE_MANIFEST_DEPENDENCY = "free_page_manifest_dependency";
    static final String INDEX_ENTRY_MISSING = "index_entry_missing";
    static final String INDEX_ENTRY_COUNT_MISMATCH = "index_entry_count_mismatch";
    static final String INDEX_ENTRY_ERROR = "index_entry_error";
    static final String NOT_NULL_VIOLATION = "not_null_violation";
    static final String TYPMOD_VIOLATION = "typmod_violation";
    static final String DOMAIN_VIOLATION = "domain_violation";
    static final String DOMAIN_CHECK_ERROR = "domain_check_error";
    static final String CHECK_VIOLATION = "check_violation";
    static final String CHECK_ERROR = "check_error";
    static final String UNIQUE_VIOLATION = "unique_violation";
    static final String FOREIGN_KEY_VIOLATION = "foreign_key_violation";
    static final String EXCLUSION_VIOLATION = "exclusion_violation";
    static final String UNPARSABLE_DEFINITION = "unparsable_definition";
    static final String MISSING_HOST_FUNCTION = "missing_host_function";
    static final String MISSING_HOST_TYPE = "missing_host_type";
    static final String MISSING_LOADED_DATA = "missing_loaded_data";
    static final String TABLE_UNREADABLE = "table_unreadable";
    static final String INDEX_UNREADABLE = "index_unreadable";
    static String detail(String kind) {
        return switch (kind) {
            case META_INVALID -> "The pinned generation's meta slot no longer verifies: a later open would select the other slot.";
            case MANIFEST_PAGE_MISMATCH -> "A page the generation's commit manifest lists, or a manifest-overflow page, no longer carries its recorded identity.";
            case KEY_BLOCK_MISMATCH -> "An encrypted file's selected key-block copy (pages 2-3, selected as open selects) is not the copy the owning process holds: altered at rest under a live owner. page is the selected copy's page, or 2 when no copy can be selected.";
            case CATALOG_PAGE_CORRUPT -> "A catalog page fails verification or does not decode.";
            case CATALOG_MISMATCH -> "The stored catalog is not the encoding of the snapshot's catalog.";
            case SEQUENCE_OUT_OF_RANGE -> "A sequence's current value lies outside its minimum and maximum.";
            case PAGE_OUT_OF_RANGE -> "A pointer names a page outside the body range [first body page, page_count). key is set when an overflow pointer of a row names it.";
            case PAGE_REACHED_TWICE -> "A pointer names a page the walk already reached: two trees, two nodes, or two overflow values share a page. key is set when an overflow pointer of a row names it.";
            case PAGE_CORRUPT -> "A tree page fails its checksum or authentication tag, or its node structure does not decode.";
            case PAGE_TYPE_WRONG -> "A tree pointer names a page of another type.";
            case TREE_DEPTH_UNEVEN -> "A leaf lies at a different depth from the tree's first leaf.";
            case KEYS_UNORDERED -> "A node's keys or separators do not ascend strictly. Reported at most once per page.";
            case SEPARATOR_VIOLATION -> "A node holds a key outside the bounds its parent's separators give it. Reported at most once per page.";
            case LEAF_NOT_CANONICAL -> "A leaf parses but is not the writer's encoding of its own keys and stored values: its key prefix is not the longest one stored exactly when it saves bytes, or a column region is not of its smallest kind (or not that kind's one layout). Reported at most once per page.";
            case ROW_KEY_NOT_PRIMARY_KEY -> "A row is stored under a key that is not the primary-key encoding of its values.";
            case VALUE_UNDECODABLE -> "A stored inline value does not decode as its column's type.";
            case OVERFLOW_CHAIN_CORRUPT -> "An out-of-line value's chain fails verification, ends early, revisits a page, or does not decompress or decode to its column's type. page is the row's leaf.";
            case ROW_COUNT_MISMATCH -> "The table's persisted row count differs from the rows its tree holds.";
            case GIST_BOUNDS_VIOLATION -> "A GiST interior's bound for a child does not contain every bound in that child.";
            case LIVE_COUNT_MISMATCH -> "The live page count in the meta differs from the pages reachable from the catalog root. Not reported when any tree was unreadable.";
            case FREE_LIST_CORRUPT -> "A free-list page fails verification or does not decode, or the chain leaves the body range or revisits a page.";
            case FREE_PAGE_OUT_OF_RANGE -> "The free list names a page outside the body range.";
            case FREE_PAGE_DUPLICATE -> "The free list names a page twice.";
            case FREE_PAGE_LIVE -> "The free list names a reachable page, or a free-list page is itself reachable.";
            case FREE_PAGE_MANIFEST_DEPENDENCY -> "The free list names a page the generation's commit manifest depends on.";
            case INDEX_ENTRY_MISSING -> "A row derives an index entry the index does not hold. key is the row's storage key.";
            case INDEX_ENTRY_COUNT_MISMATCH -> "The index holds entries no row derives.";
            case INDEX_ENTRY_ERROR -> "Deriving a row's index entry raised an error, where the write that stored it succeeded.";
            case NOT_NULL_VIOLATION -> "A NOT NULL column holds NULL, or a non-NULL value holds NULL in a composite field declared NOT NULL (at any depth). object is the table.";
            case TYPMOD_VIOLATION -> "A value exceeds its column's typmod (varchar length, char(n) length, numeric precision or scale, temporal precision), including an array element (the array's element typmod) and a composite field (its field's typmod). object is the table.";
            case DOMAIN_VIOLATION -> "A value fails its column's domain check plan: a NULL where the domain chain is NOT NULL, or a domain CHECK that is FALSE, on the value or an element or field of it. object is the table.";
            case DOMAIN_CHECK_ERROR -> "A domain CHECK raises an error evaluating a stored value. object is the table.";
            case CHECK_VIOLATION -> "A row does not satisfy a CHECK constraint. object is the constraint.";
            case CHECK_ERROR -> "Evaluating a CHECK constraint on a row raised an error. object is the constraint.";
            case UNIQUE_VIOLATION -> "Two rows share a key a UNIQUE index or primary key forbids. object is the index; key is the second row's storage key.";
            case FOREIGN_KEY_VIOLATION -> "A referencing row's key has no referenced row. object is the constraint.";
            case EXCLUSION_VIOLATION -> "A row conflicts under an EXCLUDE constraint with a row of lesser storage key (each conflicting pair reported once, at its later row). object is the constraint; key is the later row's storage key.";
            default -> throw new IllegalArgumentException(kind);
        };
    }
}
