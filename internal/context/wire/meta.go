package wire

// Meta keys stored on core.Message.Meta by the wire adapters. The engine may
// carry them through untouched; the renderers read them back to preserve
// protocol fields that the portable message model does not name explicitly.
//
// All values are strings because core.Message.Meta is map[string]string. JSON
// values (raw_block, cache_control) are stored as their original JSON text.
const (
	// MetaMsgIndex is the zero-based index of the source wire message (or
	// Responses input item). Synthetic messages omit it.
	MetaMsgIndex = "msg_index"
	// MetaBlockIndex is the zero-based index of the content block/part inside
	// the source message.
	MetaBlockIndex = "block_index"
	// MetaRawBlock is the exact JSON object of the source content block. The
	// renderer starts from it so cache_control and vendor extensions survive.
	MetaRawBlock = "raw_block"
	// MetaContentString records that the source message used a bare string
	// content value rather than a block array.
	MetaContentString = "content_string"
	// MetaOriginalText is the text extracted at parse time. Renderers compare it
	// with Message.Text to decide whether a block was edited or merely
	// re-rendered.
	MetaOriginalText = "original_text"
	// MetaIsError marks an Anthropic tool_result / Responses output as an error.
	MetaIsError = "is_error"
	// MetaToolName is the provider function name for a tool result.
	MetaToolName = "tool_name"
	// MetaItemID is the Responses output-item id (distinct from call_id).
	MetaItemID = "item_id"
	// MetaCacheControl carries a block-level cache_control object when the
	// caller constructs a block without a raw block.
	MetaCacheControl = "cache_control"
	// MetaSignature carries an Anthropic thinking signature.
	MetaSignature = "signature"
	// MetaEncryptedContent carries a Responses reasoning encrypted_content.
	MetaEncryptedContent = "encrypted_content"
	// MetaImageURL / MetaImageDetail / MetaMediaType / MetaData describe an image
	// when no raw block is available.
	MetaImageURL    = "image_url"
	MetaImageDetail = "image_detail"
	MetaMediaType   = "media_type"
	MetaData        = "data"
	// MetaURL is the image URL for synthetic Anthropic image blocks.
	MetaURL = "url"
)
