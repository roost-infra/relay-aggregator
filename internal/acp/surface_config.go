package acp

// This file ports kernel/src/surface-config.ts (the remaining functional
// surface not already carried by compress-tools.go): the tri-state section
// helper is ApplySectionOverrides in compress_tools.go, and this file adds the
// two tool-surface helpers packs.ts relies on to make a pack's ToolPrompts
// actionable — cloneWithDescriptions and applyAcpToolOverrides.
//
// Go cannot express the structural AcpToolLike constraint over arbitrary
// structs, so the helpers operate on the JSON object model hosts already use
// for wire tools: map[string]any (encoding/json) or *jsObject (ordered JSON).

// CloneWithDescriptions mirrors cloneWithDescriptions: deep-clone a JSON-like
// tool parameter schema, replacing the `description` of every property whose
// name matches an override key, at any nesting depth. Returns the input when
// there are no overrides. Never mutates the input.
func CloneWithDescriptions(schema any, overrides map[string]string) any {
	if len(overrides) == 0 {
		return schema
	}
	return cloneNodeWithDescriptions(schema, overrides)
}

func cloneNodeWithDescriptions(node any, overrides map[string]string) any {
	switch typed := node.(type) {
	case *jsArray:
		items := make([]any, 0, len(typed.items))
		for _, item := range typed.items {
			items = append(items, cloneNodeWithDescriptions(item, overrides))
		}
		return &jsArray{items: items}
	case []any:
		items := make([]any, 0, len(typed))
		for _, item := range typed {
			items = append(items, cloneNodeWithDescriptions(item, overrides))
		}
		return items
	case *jsObject:
		out := newJSObject()
		for _, name := range crushOrderedKeys(typed) {
			cloned := cloneNodeWithDescriptions(typed.values[name], overrides)
			if description, ok := overrides[name]; ok {
				cloned = withDescription(cloned, description)
			}
			out.set(name, cloned)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for name, value := range typed {
			cloned := cloneNodeWithDescriptions(value, overrides)
			if description, ok := overrides[name]; ok {
				cloned = withDescription(cloned, description)
			}
			out[name] = cloned
		}
		return out
	default:
		return node
	}
}

// withDescription mirrors the upstream guard: only a non-array object receives
// the replaced description.
func withDescription(cloned any, description string) any {
	switch typed := cloned.(type) {
	case *jsObject:
		copied := typed.clone()
		copied.set("description", description)
		return copied
	case map[string]any:
		copied := make(map[string]any, len(typed)+1)
		for key, value := range typed {
			copied[key] = value
		}
		copied["description"] = description
		return copied
	default:
		return cloned
	}
}

// CloneWithDescriptionsOrdered is a convenience wrapper for ordered-JSON
// hosts that pass a *jsObject schema.
func CloneWithDescriptionsOrdered(schema *jsObject, overrides map[string]string) *jsObject {
	if len(overrides) == 0 || schema == nil {
		return schema
	}
	cloned, _ := cloneNodeWithDescriptions(schema, overrides).(*jsObject)
	return cloned
}

func surfaceObjectGet(object any, key string) (any, bool) {
	switch typed := object.(type) {
	case *jsObject:
		return typed.get(key)
	case map[string]any:
		value, ok := typed[key]
		return value, ok
	}
	return nil, false
}

func surfaceObjectSet(object any, key string, value any) any {
	switch typed := object.(type) {
	case *jsObject:
		copied := typed.clone()
		copied.set(key, value)
		return copied
	case map[string]any:
		copied := make(map[string]any, len(typed)+1)
		for name, current := range typed {
			copied[name] = current
		}
		copied[key] = value
		return copied
	}
	return object
}

func isSurfaceObject(value any) bool {
	switch value.(type) {
	case *jsObject, map[string]any:
		return true
	}
	return false
}

// ApplyACPToolOverrides mirrors applyAcpToolOverrides: apply per-name surface
// overrides to ACP tool definitions. Handles the three wire shapes:
// anthropic {name, description, input_schema}, openai
// {type, function: {name, description, parameters}}, and responses flat
// {type, name, description, parameters}. Returns a new slice; the shared tool
// constants are never mutated. Tools without an override pass through by
// reference.
func ApplyACPToolOverrides(tools []any, overrides *ToolPrompts) []any {
	out := make([]any, len(tools))
	copy(out, tools)
	if overrides == nil {
		return out
	}
	for index, tool := range out {
		name := ""
		if function, ok := surfaceObjectGet(tool, "function"); ok && isSurfaceObject(function) {
			if value, ok := surfaceObjectGet(function, "name"); ok {
				if text, ok := value.(string); ok {
					name = text
				}
			}
		}
		if name == "" {
			if value, ok := surfaceObjectGet(tool, "name"); ok {
				if text, ok := value.(string); ok {
					name = text
				}
			}
		}
		if name == "" {
			continue
		}
		override, ok := (*overrides)[name]
		if !ok {
			continue
		}
		if function, ok := surfaceObjectGet(tool, "function"); ok && isSurfaceObject(function) {
			updatedFunction := function
			if override.Description != nil {
				updatedFunction = surfaceObjectSet(updatedFunction, "description", *override.Description)
			}
			if override.ParamDescriptions != nil {
				parameters, _ := surfaceObjectGet(updatedFunction, "parameters")
				updatedFunction = surfaceObjectSet(updatedFunction, "parameters",
					CloneWithDescriptions(parameters, override.ParamDescriptions))
			}
			out[index] = surfaceObjectSet(tool, "function", updatedFunction)
			continue
		}
		hasInputSchema := false
		if _, ok := surfaceObjectGet(tool, "input_schema"); ok {
			hasInputSchema = true
		}
		updated := tool
		if override.Description != nil {
			updated = surfaceObjectSet(updated, "description", *override.Description)
		}
		if override.ParamDescriptions != nil {
			schemaKey := "parameters"
			if hasInputSchema {
				schemaKey = "input_schema"
			}
			schema, _ := surfaceObjectGet(updated, schemaKey)
			updated = surfaceObjectSet(updated, schemaKey, CloneWithDescriptions(schema, override.ParamDescriptions))
		}
		out[index] = updated
	}
	return out
}
