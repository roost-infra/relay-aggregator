package acp

import "fmt"

// MessageFilterContext mirrors MessageFilterContext in
// kernel/src/filter/types.ts.
type MessageFilterContext struct {
	Text              string
	Role              string
	MessageIndex      int
	TotalMessages     int
	ToolName          *string
	ModelContextLimit *int
}

// FilterAction mirrors FilterResult["action"].
type FilterAction string

const (
	FilterActionKeep   FilterAction = "keep"
	FilterActionModify FilterAction = "modify"
	FilterActionDrop   FilterAction = "drop"
)

// FilterResult mirrors FilterResult in kernel/src/filter/types.ts.
type FilterResult struct {
	Action FilterAction
	Text   *string
	Reason *string
}

// MessageFilter mirrors MessageFilter. Upstream's interface method maps to the
// Filter function field; a nil Filter behaves like a filter that throws (the
// apply loop catches and skips it).
type MessageFilter struct {
	Name         string
	Version      string
	Description  string
	Filter       func(ctx MessageFilterContext) FilterResult
	KeepLastOnly bool
}

// MessageFilterConfig mirrors one entry of MessageFilterConfig.
type MessageFilterConfig struct {
	Enabled bool
}

// MessageFiltersConfig mirrors MessageFiltersConfig.
type MessageFiltersConfig struct {
	Enabled bool
	Filters map[string]MessageFilterConfig
}

// ApplyResult mirrors ApplyResult in kernel/src/filter/apply.ts.
type ApplyResult struct {
	Messages      []CoreMessage
	PartsFiltered int
	PartsDropped  int
	PartsModified int
}

// The filter registry is process-global, exactly like upstream's module-level
// Map. Go maps do not preserve insertion order, so the order slice mirrors
// Map's semantics: first registration position is kept on re-registration.
var (
	messageFilterRegistry = map[string]MessageFilter{}
	messageFilterOrder    []string
)

// RegisterMessageFilter mirrors registerMessageFilter(). Registering the same
// name with a different version fails with upstream's exact message;
// re-registering the same version overwrites in place.
func RegisterMessageFilter(filter MessageFilter) error {
	if existing, ok := messageFilterRegistry[filter.Name]; ok && existing.Version != filter.Version {
		return fmt.Errorf(
			"Message filter %q already registered with version %s, cannot register version %s.",
			filter.Name, existing.Version, filter.Version,
		)
	}
	if _, ok := messageFilterRegistry[filter.Name]; !ok {
		messageFilterOrder = append(messageFilterOrder, filter.Name)
	}
	messageFilterRegistry[filter.Name] = filter
	return nil
}

// GetMessageFilter mirrors getMessageFilter().
func GetMessageFilter(name string) (MessageFilter, bool) {
	filter, ok := messageFilterRegistry[name]
	return filter, ok
}

// ListMessageFilters mirrors listMessageFilters() and returns registration
// order.
func ListMessageFilters() []MessageFilter {
	filters := make([]MessageFilter, 0, len(messageFilterOrder))
	for _, name := range messageFilterOrder {
		filters = append(filters, messageFilterRegistry[name])
	}
	return filters
}

// ClearMessageFilters mirrors clearMessageFilters().
func ClearMessageFilters() {
	messageFilterRegistry = map[string]MessageFilter{}
	messageFilterOrder = nil
}

// ApplyMessageFilters mirrors applyMessageFilters() from
// kernel/src/filter/apply.ts. Messages are shallow-copied; text rewrites
// replace the copy's Text pointer.
func ApplyMessageFilters(messages []CoreMessage, config *MessageFiltersConfig) ApplyResult {
	unchanged := ApplyResult{Messages: messages}
	if config == nil || !config.Enabled {
		return unchanged
	}
	active := make([]MessageFilter, 0, len(messageFilterRegistry))
	for _, filter := range ListMessageFilters() {
		entry, ok := config.Filters[filter.Name]
		if ok && !entry.Enabled {
			continue
		}
		active = append(active, filter)
	}
	if len(active) == 0 {
		return unchanged
	}

	working := make([]CoreMessage, len(messages))
	copy(working, messages)
	result := ApplyResult{Messages: working}
	total := len(working)

	immediate := make([]MessageFilter, 0, len(active))
	for _, filter := range active {
		if !filter.KeepLastOnly {
			immediate = append(immediate, filter)
		}
	}
	for index := range working {
		message := working[index]
		text := ""
		if message.Text != nil {
			text = *message.Text
		}
		if text == "" {
			continue
		}
		current := text
		ctx := MessageFilterContext{
			Text:          current,
			Role:          string(message.Role),
			MessageIndex:  index,
			TotalMessages: total,
			ToolName:      message.ToolName,
		}
		for _, filter := range immediate {
			decision, ok := applyMessageFilterSafely(filter, ctx)
			if !ok || decision.Action == FilterActionKeep {
				continue
			}
			result.PartsFiltered++
			switch decision.Action {
			case FilterActionDrop:
				current = ""
				result.PartsDropped++
			case FilterActionModify:
				if decision.Text != nil {
					current = *decision.Text
					result.PartsModified++
				}
			}
			ctx.Text = current
		}
		if current != text {
			updated := message
			updated.Text = &current
			working[index] = updated
		}
	}

	for _, filter := range active {
		if !filter.KeepLastOnly {
			continue
		}
		foundLast := false
		for index := len(working) - 1; index >= 0; index-- {
			message := working[index]
			text := ""
			if message.Text != nil {
				text = *message.Text
			}
			if text == "" {
				continue
			}
			ctx := MessageFilterContext{
				Text:          text,
				Role:          string(message.Role),
				MessageIndex:  index,
				TotalMessages: total,
				ToolName:      message.ToolName,
			}
			decision, ok := applyMessageFilterSafely(filter, ctx)
			if !ok || (decision.Action != FilterActionDrop && decision.Action != FilterActionModify) {
				continue
			}
			if foundLast {
				result.PartsFiltered++
				result.PartsDropped++
				emptied := message
				empty := ""
				emptied.Text = &empty
				working[index] = emptied
				continue
			}
			foundLast = true
			if decision.Action == FilterActionModify && decision.Text != nil {
				result.PartsFiltered++
				result.PartsModified++
				updated := message
				updated.Text = decision.Text
				working[index] = updated
			}
		}
	}

	return result
}

func applyMessageFilterSafely(filter MessageFilter, ctx MessageFilterContext) (result FilterResult, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	if filter.Filter == nil {
		return FilterResult{}, false
	}
	return filter.Filter(ctx), true
}
