// Generated data from d2ba131fb81233097f52e990f197be703a02fb75.
// Regenerate only with mise run csharp-native:codegen.
namespace Jed;

public static class IntegrityKinds
{
    public const string MetaInvalid = "meta_invalid";
    public const string ManifestPageMismatch = "manifest_page_mismatch";
    public const string KeyBlockMismatch = "key_block_mismatch";
    public const string CatalogPageCorrupt = "catalog_page_corrupt";
    public const string CatalogMismatch = "catalog_mismatch";
    public const string SequenceOutOfRange = "sequence_out_of_range";
    public const string PageOutOfRange = "page_out_of_range";
    public const string PageReachedTwice = "page_reached_twice";
    public const string PageCorrupt = "page_corrupt";
    public const string PageTypeWrong = "page_type_wrong";
    public const string TreeDepthUneven = "tree_depth_uneven";
    public const string KeysUnordered = "keys_unordered";
    public const string SeparatorViolation = "separator_violation";
    public const string LeafNotCanonical = "leaf_not_canonical";
    public const string RowKeyNotPrimaryKey = "row_key_not_primary_key";
    public const string ValueUndecodable = "value_undecodable";
    public const string OverflowChainCorrupt = "overflow_chain_corrupt";
    public const string RowCountMismatch = "row_count_mismatch";
    public const string GistBoundsViolation = "gist_bounds_violation";
    public const string LiveCountMismatch = "live_count_mismatch";
    public const string FreeListCorrupt = "free_list_corrupt";
    public const string FreePageOutOfRange = "free_page_out_of_range";
    public const string FreePageDuplicate = "free_page_duplicate";
    public const string FreePageLive = "free_page_live";
    public const string FreePageManifestDependency = "free_page_manifest_dependency";
    public const string IndexEntryMissing = "index_entry_missing";
    public const string IndexEntryCountMismatch = "index_entry_count_mismatch";
    public const string IndexEntryError = "index_entry_error";
    public const string NotNullViolation = "not_null_violation";
    public const string TypmodViolation = "typmod_violation";
    public const string DomainViolation = "domain_violation";
    public const string DomainCheckError = "domain_check_error";
    public const string CheckViolation = "check_violation";
    public const string CheckError = "check_error";
    public const string UniqueViolation = "unique_violation";
    public const string ForeignKeyViolation = "foreign_key_violation";
    public const string ExclusionViolation = "exclusion_violation";
    public const string UnparsableDefinition = "unparsable_definition";
    public const string MissingHostFunction = "missing_host_function";
    public const string MissingHostType = "missing_host_type";
    public const string MissingLoadedData = "missing_loaded_data";
    public const string TableUnreadable = "table_unreadable";
    public const string IndexUnreadable = "index_unreadable";
}
