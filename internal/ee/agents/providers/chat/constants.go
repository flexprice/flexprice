package chat

const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

const ToolTypeFunction = "function"

const (
	ToolChoiceAuto     = "auto"
	ToolChoiceRequired = "required"
	ToolChoiceNone     = "none"
)

const (
	FinishReasonStop      = "stop"
	FinishReasonToolCalls = "tool_calls"
	FinishReasonLength    = "length"
)

const (
	ContentTypeText     = "text"
	ContentTypeFile     = "file"
	ContentTypeImageURL = "image_url"
)

const ResponseFormatJSONSchema = "json_schema"
