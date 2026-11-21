package acp

import (
	"strings"
	"testing"
)

func withCleanFilterRegistry(t *testing.T) {
	t.Helper()
	ClearMessageFilters()
	t.Cleanup(ClearMessageFilters)
}

func TestApplyMessageFiltersDisabled(t *testing.T) {
	withCleanFilterRegistry(t)
	messages := []CoreMessage{testMessage("m1", RoleUser)}
	result := ApplyMessageFilters(messages, nil)
	if result.PartsFiltered != 0 || len(result.Messages) != 1 {
		t.Fatalf("result = %+v", result)
	}
	if err := RegisterMessageFilter(MessageFilter{
		Name: "shout", Version: "1", Description: "upper",
		Filter: func(ctx MessageFilterContext) FilterResult {
			text := strings.ToUpper(ctx.Text)
			return FilterResult{Action: FilterActionModify, Text: &text}
		},
	}); err != nil {
		t.Fatal(err)
	}
	disabled := ApplyMessageFilters(messages, &MessageFiltersConfig{Enabled: false})
	if disabled.PartsModified != 0 || *disabled.Messages[0].Text != "m1" {
		t.Fatalf("disabled result = %+v", disabled)
	}
}

func TestApplyMessageFiltersModifyAndDrop(t *testing.T) {
	withCleanFilterRegistry(t)
	if err := RegisterMessageFilter(MessageFilter{
		Name: "shout", Version: "1", Description: "upper",
		Filter: func(ctx MessageFilterContext) FilterResult {
			text := strings.ToUpper(ctx.Text)
			return FilterResult{Action: FilterActionModify, Text: &text}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := RegisterMessageFilter(MessageFilter{
		Name: "drop-secret", Version: "1", Description: "drop",
		Filter: func(ctx MessageFilterContext) FilterResult {
			if strings.Contains(strings.ToLower(ctx.Text), "secret") {
				return FilterResult{Action: FilterActionDrop}
			}
			return FilterResult{Action: FilterActionKeep}
		},
	}); err != nil {
		t.Fatal(err)
	}
	messages := []CoreMessage{
		ccrTextMessage("m1", RoleUser, "hello"),
		ccrTextMessage("m2", RoleUser, "a secret here"),
		{ID: "m3", Role: RoleUser, ContentType: ContentTypeText},
	}
	result := ApplyMessageFilters(messages, &MessageFiltersConfig{Enabled: true})
	if result.PartsModified != 2 || result.PartsDropped != 1 || result.PartsFiltered != 3 {
		t.Fatalf("tally = %+v", result)
	}
	if *result.Messages[0].Text != "HELLO" {
		t.Fatalf("modified = %q", *result.Messages[0].Text)
	}
	// The upper pass runs first; the drop pass sees the modified text.
	if *result.Messages[1].Text != "" {
		t.Fatalf("dropped = %q", *result.Messages[1].Text)
	}
	if *messages[0].Text != "hello" || *messages[1].Text != "a secret here" {
		t.Fatal("input messages must not be mutated")
	}
	if result.Messages[2].Text != nil {
		t.Fatal("messages without text stay untouched")
	}
}

func TestApplyMessageFiltersPerFilterConfigAndKeepLastOnly(t *testing.T) {
	withCleanFilterRegistry(t)
	if err := RegisterMessageFilter(MessageFilter{
		Name: "shout", Version: "1", Description: "upper",
		Filter: func(ctx MessageFilterContext) FilterResult {
			text := strings.ToUpper(ctx.Text)
			return FilterResult{Action: FilterActionModify, Text: &text}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := RegisterMessageFilter(MessageFilter{
		Name: "last-only", Version: "1", Description: "drop all but last",
		KeepLastOnly: true,
		Filter: func(ctx MessageFilterContext) FilterResult {
			return FilterResult{Action: FilterActionDrop}
		},
	}); err != nil {
		t.Fatal(err)
	}
	messages := []CoreMessage{
		ccrTextMessage("m1", RoleUser, "one"),
		ccrTextMessage("m2", RoleUser, "two"),
		ccrTextMessage("m3", RoleUser, "three"),
	}
	config := &MessageFiltersConfig{
		Enabled: true,
		Filters: map[string]MessageFilterConfig{
			"shout":     {Enabled: false},
			"last-only": {Enabled: true},
		},
	}
	result := ApplyMessageFilters(messages, config)
	if *result.Messages[0].Text != "" || *result.Messages[1].Text != "" || *result.Messages[2].Text != "three" {
		t.Fatalf("keep-last-only = %q/%q/%q",
			*result.Messages[0].Text, *result.Messages[1].Text, *result.Messages[2].Text)
	}
	if result.PartsDropped != 2 || result.PartsFiltered != 2 {
		t.Fatalf("tally = %+v", result)
	}
	// keepLastOnly does not get the immediate modify pass.
	if strings.Contains(*result.Messages[2].Text, "THREE") {
		t.Fatal("keepLastOnly filters must not run in the immediate pass")
	}
}

func TestRegisterMessageFilterVersionConflict(t *testing.T) {
	withCleanFilterRegistry(t)
	filter := MessageFilter{Name: "f", Version: "1", Description: "d"}
	if err := RegisterMessageFilter(filter); err != nil {
		t.Fatal(err)
	}
	if err := RegisterMessageFilter(filter); err != nil {
		t.Fatalf("same-version re-registration should overwrite: %v", err)
	}
	conflict := filter
	conflict.Version = "2"
	err := RegisterMessageFilter(conflict)
	if err == nil || err.Error() != `Message filter "f" already registered with version 1, cannot register version 2.` {
		t.Fatalf("conflict error = %v", err)
	}
	if _, ok := GetMessageFilter("f"); !ok {
		t.Fatal("original registration must survive")
	}
}
