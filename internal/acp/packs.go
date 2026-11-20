package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// This file ports kernel/src/packs.ts: named, swappable prompt-pack surfaces
// layered on the kernel's surface-override primitives (CompressPromptSections,
// ToolPrompts, NudgePromptSections, ResolvePrompts).
//
// A pack is a name plus a sanitized surface. Packs come from pluggable
// PackSources consulted in resolver order (first hit wins), so hosts compose
// their own discovery chain (project dir > user dir > builtin). The kernel
// surface is host-agnostic; host-specific surface travels under `adapters`
// as opaque data each host validates itself.

// ToolPromptOverride mirrors ToolPromptOverrides: per-tool surface overrides.
type ToolPromptOverride struct {
	Description       *string           `json:"description,omitempty"`
	ParamDescriptions map[string]string `json:"paramDescriptions,omitempty"`
}

// ToolPrompts mirrors ToolPrompts: tool name -> surface overrides.
type ToolPrompts map[string]ToolPromptOverride

// PromptPackFile mirrors PromptPackFile: raw on-disk pack JSON (user-authored
// file or installer payload). Every field optional; sanitized into a
// PackSurface before use.
type PromptPackFile struct {
	Name           *string `json:"name"`
	Version        *string `json:"version"`
	Description    *string `json:"description"`
	Prompts        any     `json:"prompts"`
	PromptSections any     `json:"promptSections"`
	NudgeSections  any     `json:"nudgeSections"`
	ToolPrompts    any     `json:"toolPrompts"`
	Adapters       any     `json:"adapters"`
}

// PackSurface mirrors PackSurface: the sanitized surface bundle a pack
// contributes. Nil maps/pointers mirror upstream `undefined`; sanitize always
// fills the four surface slots (possibly empty), exactly like upstream.
type PackSurface struct {
	Prompts        *Prompts               `json:"prompts,omitempty"`
	PromptSections CompressPromptSections `json:"promptSections,omitempty"`
	NudgeSections  map[string]*string     `json:"nudgeSections,omitempty"`
	ToolPrompts    ToolPrompts            `json:"toolPrompts,omitempty"`
	Adapters       map[string]any         `json:"adapters,omitempty"`
}

// MarshalJSON emits only the surface slots that upstream would leave defined.
// Go's omitempty drops empty maps, so the four sanitize-populated slots are
// written explicitly (as {} when empty) while a zero PackSurface marshals as
// the identity pack's {}.
func (surface PackSurface) MarshalJSON() ([]byte, error) {
	return []byte(marshalOrderedJSONObject(func(write *orderedJSONWriter) {
		if surface.Prompts != nil {
			write.Raw("prompts", marshalPartialPrompts(*surface.Prompts))
		}
		if surface.PromptSections != nil {
			write.Raw("promptSections", marshalSectionOverrides(surface.PromptSections))
		}
		if surface.NudgeSections != nil {
			write.Raw("nudgeSections", marshalNudgeSections(surface.NudgeSections))
		}
		if surface.ToolPrompts != nil {
			write.Raw("toolPrompts", marshalToolPrompts(surface.ToolPrompts))
		}
		if surface.Adapters != nil {
			write.Raw("adapters", marshalAny(surface.Adapters))
		}
	})), nil
}

func marshalPartialPrompts(prompts Prompts) string {
	return marshalOrderedJSONObject(func(write *orderedJSONWriter) {
		if prompts.CompressPhilosophy != "" {
			write.Raw("compressPhilosophy", marshalAny(prompts.CompressPhilosophy))
		}
		if prompts.HowToCompressRules != "" {
			write.Raw("howToCompressRules", marshalAny(prompts.HowToCompressRules))
		}
		if prompts.Tier2DistillRules != "" {
			write.Raw("tier2DistillRules", marshalAny(prompts.Tier2DistillRules))
		}
		if prompts.Tier3CondenseRules != "" {
			write.Raw("tier3CondenseRules", marshalAny(prompts.Tier3CondenseRules))
		}
	})
}

func marshalSectionOverrides(sections CompressPromptSections) string {
	keys := make([]string, 0, len(sections))
	for key := range sections {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return marshalOrderedJSONObject(func(write *orderedJSONWriter) {
		for _, key := range keys {
			override := sections[key]
			if !override.Present {
				continue
			}
			if override.Null {
				write.Raw(key, "null")
			} else {
				write.Raw(key, marshalAny(override.Text))
			}
		}
	})
}

func marshalNudgeSections(sections map[string]*string) string {
	keys := make([]string, 0, len(sections))
	for key := range sections {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return marshalOrderedJSONObject(func(write *orderedJSONWriter) {
		for _, key := range keys {
			if value := sections[key]; value == nil {
				write.Raw(key, "null")
			} else {
				write.Raw(key, marshalAny(*value))
			}
		}
	})
}

func marshalToolPrompts(prompts ToolPrompts) string {
	keys := make([]string, 0, len(prompts))
	for key := range prompts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return marshalOrderedJSONObject(func(write *orderedJSONWriter) {
		for _, key := range keys {
			override := prompts[key]
			write.Raw(key, marshalOrderedJSONObject(func(inner *orderedJSONWriter) {
				if override.Description != nil {
					inner.Raw("description", marshalAny(*override.Description))
				}
				if len(override.ParamDescriptions) > 0 {
					inner.Raw("paramDescriptions", marshalAny(override.ParamDescriptions))
				}
			}))
		}
	})
}

func marshalAny(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return "null"
	}
	return string(data)
}

type orderedJSONWriter struct {
	pairs []string
}

func (writer *orderedJSONWriter) Raw(key string, rawValue string) {
	writer.pairs = append(writer.pairs, marshalAny(key)+":"+rawValue)
}

func marshalOrderedJSONObject(build func(*orderedJSONWriter)) string {
	writer := &orderedJSONWriter{}
	build(writer)
	return "{" + strings.Join(writer.pairs, ",") + "}"
}

// Pack mirrors Pack: a resolved prompt pack (name + sanitized surface, tagged
// with provenance: builtin:lean, file:/home/u/.config/x/packs/lean.json, …).
type Pack struct {
	Name        string      `json:"name"`
	Version     *string     `json:"version,omitempty"`
	Description *string     `json:"description,omitempty"`
	Surface     PackSurface `json:"surface"`
	Source      string      `json:"source"`
}

// PackSource mirrors PackSource: a pluggable pack origin. Sources are
// consulted in resolver order; the first non-nil wins. Implementations must
// be safe to call per turn (sync, no throw).
type PackSource interface {
	ID() string
	Resolve(name string) *Pack
	List() []Pack
}

// PackResolver mirrors PackResolver: ordered pack resolution over pluggable
// sources.
type PackResolver struct {
	Sources []PackSource
}

// Resolve mirrors PackResolver.resolve.
func (resolver *PackResolver) Resolve(name string) *Pack {
	if !IsValidPackName(name) {
		return nil
	}
	for _, source := range resolver.Sources {
		if pack := source.Resolve(name); pack != nil {
			return pack
		}
	}
	return nil
}

// ListPacks mirrors PackResolver.listPacks: dedupe by name, first source wins.
func (resolver *PackResolver) ListPacks() []Pack {
	seen := make(map[string]struct{})
	out := make([]Pack, 0)
	for _, source := range resolver.Sources {
		for _, pack := range source.List() {
			if _, exists := seen[pack.Name]; exists {
				continue
			}
			seen[pack.Name] = struct{}{}
			out = append(out, pack)
		}
	}
	return out
}

// promptRuleKeys mirrors PROMPT_RULE_KEYS (order preserved).
var promptRuleKeys = []string{
	"compressPhilosophy",
	"howToCompressRules",
	"tier2DistillRules",
	"tier3CondenseRules",
}

// compressSectionKeys mirrors COMPRESS_SECTION_KEYS (order preserved).
var compressSectionKeys = []string{
	"acpTags", "tools", "summariesInContext", "textProtocol", "textTools",
	"functionTools", "philosophy", "howToCompress",
}

// nudgeSectionKeys mirrors NUDGE_SECTION_KEYS (order preserved).
var nudgeSectionKeys = []string{"efficiencyNote", "emergencyHeader", "t2Guidance", "t3Guidance"}

var packNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// IsValidPackName mirrors isValidPackName.
func IsValidPackName(name string) bool {
	return packNamePattern.MatchString(name) && !strings.Contains(name, "..")
}

func isPlainJSONObject(value any) bool {
	_, ok := value.(map[string]any)
	return ok
}

func triStateCompressSections(raw any, keys []string) CompressPromptSections {
	out := make(CompressPromptSections)
	if !isPlainJSONObject(raw) {
		return out
	}
	object := raw.(map[string]any)
	for _, key := range keys {
		value, exists := object[key]
		if !exists {
			continue
		}
		if text, ok := value.(string); ok {
			out[key] = SectionOverride{Present: true, Text: text}
		} else if value == nil {
			out[key] = SectionOverride{Present: true, Null: true}
		}
	}
	return out
}

func triStateNudgeSections(raw any, keys []string) map[string]*string {
	out := make(map[string]*string)
	if !isPlainJSONObject(raw) {
		return out
	}
	object := raw.(map[string]any)
	for _, key := range keys {
		value, exists := object[key]
		if !exists {
			continue
		}
		if text, ok := value.(string); ok {
			copied := text
			out[key] = &copied
		} else if value == nil {
			out[key] = nil
		}
	}
	return out
}

// SanitizePackSurface mirrors sanitizePackSurface: malformed values are
// dropped — a bad override never clobbers a good default. The `adapters`
// record is passed through opaquely for host-side validation.
func SanitizePackSurface(raw *PromptPackFile) PackSurface {
	if raw == nil {
		return PackSurface{}
	}
	prompts := Prompts{}
	if object, ok := raw.Prompts.(map[string]any); ok {
		for _, key := range promptRuleKeys {
			value, exists := object[key]
			if !exists {
				continue
			}
			text, ok := value.(string)
			if !ok {
				continue
			}
			switch key {
			case "compressPhilosophy":
				prompts.CompressPhilosophy = text
			case "howToCompressRules":
				prompts.HowToCompressRules = text
			case "tier2DistillRules":
				prompts.Tier2DistillRules = text
			case "tier3CondenseRules":
				prompts.Tier3CondenseRules = text
			}
		}
	}
	toolPrompts := ToolPrompts{}
	if object, ok := raw.ToolPrompts.(map[string]any); ok {
		for name, value := range object {
			overrideObject, ok := value.(map[string]any)
			if !ok {
				continue
			}
			out := ToolPromptOverride{}
			if description, ok := overrideObject["description"].(string); ok {
				copied := description
				out.Description = &copied
			}
			if paramsObject, ok := overrideObject["paramDescriptions"].(map[string]any); ok {
				params := make(map[string]string)
				for param, description := range paramsObject {
					if text, ok := description.(string); ok {
						params[param] = text
					}
				}
				if len(params) > 0 {
					out.ParamDescriptions = params
				}
			}
			if out.Description != nil || len(out.ParamDescriptions) > 0 {
				toolPrompts[name] = out
			}
		}
	}
	surface := PackSurface{
		Prompts:        &prompts,
		PromptSections: triStateCompressSections(raw.PromptSections, compressSectionKeys),
		NudgeSections:  triStateNudgeSections(raw.NudgeSections, nudgeSectionKeys),
		ToolPrompts:    toolPrompts,
	}
	if adapters, ok := raw.Adapters.(map[string]any); ok {
		surface.Adapters = adapters
	}
	return surface
}

// DefaultPack mirrors defaultPack: the identity pack.
var DefaultPack = Pack{
	Name:        "default",
	Version:     stringPointer("1.0.0"),
	Description: stringPointer("Built-in defaults (no overrides)."),
	Source:      "builtin:default",
	Surface:     PackSurface{},
}

// LeanToolPrompts mirrors LEAN_TOOL_PROMPTS.
var LeanToolPrompts = ToolPrompts{
	"compress": {
		Description: stringPointer(leanToolPromptDescriptionCompress),
		ParamDescriptions: map[string]string{
			"content": leanToolParamDescriptionCompressContent,
		},
	},
	"decompress":     {Description: stringPointer(leanToolPromptDescriptionDecompress)},
	"search_context": {Description: stringPointer(leanToolPromptDescriptionSearchContext)},
	"acp_status":     {Description: stringPointer(leanToolPromptDescriptionAcpStatus)},
}

func nullSection() SectionOverride {
	return SectionOverride{Present: true, Null: true}
}

func textSection(text string) SectionOverride {
	return SectionOverride{Present: true, Text: text}
}

// LeanPromptSections mirrors LEAN_PROMPT_SECTIONS.
var LeanPromptSections = CompressPromptSections{
	"acpTags":              textSection(leanACPTagsSection),
	"summariesInContext":   textSection(leanSummariesInContextSection),
	"tools":                nullSection(),
	"philosophy":           nullSection(),
	"whenToCompress":       nullSection(),
	"whenNotToCompress":    nullSection(),
	"howToCompress":        textSection(LeanHowToCompress),
	"multiTierIntro":       nullSection(),
	"tier2":                nullSection(),
	"tier3":                nullSection(),
	"decompressPhilosophy": nullSection(),
	"contextBreakdown":     nullSection(),
	"throttleRetry":        nullSection(),
}

// LeanPack mirrors leanPack.
var LeanPack = Pack{
	Name:        "lean",
	Version:     stringPointer("1.0.0"),
	Description: stringPointer(LeanPackDescription),
	Source:      "builtin:lean",
	Surface: PackSurface{
		PromptSections: LeanPromptSections,
		ToolPrompts:    LeanToolPrompts,
		Adapters: map[string]any{
			"pi": map[string]any{
				"promptSections": LeanPromptSections,
				"toolExtras": map[string]any{
					"compress":       emptyToolExtras(),
					"decompress":     emptyToolExtras(),
					"search_context": emptyToolExtras(),
					"acp_status":     emptyToolExtras(),
				},
			},
		},
	},
}

func emptyToolExtras() map[string]any {
	return map[string]any{
		"promptSnippet":    "",
		"promptGuidelines": []any{},
	}
}

func stringPointer(value string) *string {
	return &value
}

var builtinRegistry = []*Pack{&DefaultPack, &LeanPack}

// BuiltinSource mirrors builtinSource.
var BuiltinSource PackSource = builtinPackSource{}

type builtinPackSource struct{}

func (builtinPackSource) ID() string { return "builtin" }

func (builtinPackSource) Resolve(name string) *Pack {
	for _, pack := range builtinRegistry {
		if pack.Name == name {
			return pack
		}
	}
	return nil
}

func (builtinPackSource) List() []Pack {
	out := make([]Pack, 0, len(builtinRegistry))
	for _, pack := range builtinRegistry {
		out = append(out, *pack)
	}
	return out
}

func readPackFile(file string) *PromptPackFile {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	// JSON.parse yields null / a primitive / an array for these files; only a
	// plain object is a pack (a Go struct decode would silently accept null).
	var probe any
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil
	}
	if _, ok := probe.(map[string]any); !ok {
		return nil
	}
	var parsed PromptPackFile
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil
	}
	return &parsed
}

// DirPackSource mirrors createDirPackSource: `<dir>/<name>.json` files.
type DirPackSource struct {
	sourceID string
	dir      string
}

// CreateDirPackSource mirrors createDirPackSource.
func CreateDirPackSource(id string, dir string) *DirPackSource {
	return &DirPackSource{sourceID: id, dir: dir}
}

// ID mirrors PackSource.id.
func (source *DirPackSource) ID() string { return source.sourceID }

// Resolve mirrors the dir source's resolve. Identity is the FILENAME, never
// the internal `name` field: config refs point at the file, so a content-side
// rename must not change the resolution key.
func (source *DirPackSource) Resolve(name string) *Pack {
	if !IsValidPackName(name) {
		return nil
	}
	file := filepath.Join(source.dir, name+".json")
	raw := readPackFile(file)
	if raw == nil {
		return nil
	}
	return &Pack{
		Name:        name,
		Version:     raw.Version,
		Description: raw.Description,
		Surface:     SanitizePackSurface(raw),
		Source:      "file:" + file,
	}
}

// List mirrors the dir source's list. Node's readdirSync order is
// host-dependent; the Go port sorts file names so pack listings are
// deterministic (documented in doc.go).
func (source *DirPackSource) List() []Pack {
	entries, err := os.ReadDir(source.dir)
	if err != nil {
		return []Pack{}
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	out := make([]Pack, 0, len(names))
	for _, fileName := range names {
		pack := source.Resolve(strings.TrimSuffix(fileName, ".json"))
		if pack != nil {
			out = append(out, *pack)
		}
	}
	return out
}

// CreatePackResolver mirrors createPackResolver.
func CreatePackResolver(sources []PackSource) *PackResolver {
	return &PackResolver{Sources: sources}
}

// DefaultPackSources mirrors defaultPackSources: project pack dir, then any
// user pack dirs, then the builtin registry. Directory paths are host policy —
// the kernel only assembles the chain.
func DefaultPackSources(projectDir string, userDirs []string) []PackSource {
	sources := make([]PackSource, 0, len(userDirs)+2)
	sources = append(sources, CreateDirPackSource("project", projectDir))
	for _, dir := range userDirs {
		sources = append(sources, CreateDirPackSource("user", dir))
	}
	sources = append(sources, BuiltinSource)
	return sources
}

// LeanHowToCompressFor mirrors leanHowToCompress(languagePreservation): false
// (the default) returns the base text untouched, so the builtin lean surface
// stays byte-identical; true appends the opt-in language-preservation rule.
func LeanHowToCompressFor(languagePreservation bool) string {
	if languagePreservation {
		return LeanHowToCompress + "\n\n" + LanguagePreservationRule
	}
	return LeanHowToCompress
}

// init mirrors packs.ts' module-init fail-fast: the timeline rule is inserted
// after the anchor bullet, so a moved anchor must fail loudly, not silently
// ship a variant without the rule.
func init() {
	anchor := "- Message refs of key anchors (m00420, m00510–m00520) for decompress."
	composite := strings.Replace(LeanHowToCompress, anchor, anchor+"\n"+TimelineRuleLine, 1)
	if composite != LeanHowToCompressTimestamped {
		panic("packs: TIMELINE anchor bullet missing from LeanHowToCompress")
	}
}
