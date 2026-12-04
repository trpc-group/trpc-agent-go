//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package tool

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// SchemaChangeKind names one rewrite NormalizeSchema made to a JSON Schema.
// Callers use it to log or count how their tools' schemas were adjusted
// without logging schema contents.
type SchemaChangeKind string

// The rewrites NormalizeSchema can make. Each keeps a tool schema valid for
// the Schema type instead of silently dropping keywords the type cannot hold.
const (
	// SchemaChangeOneOf means oneOf branches were appended to anyOf. The two
	// differ only in that oneOf forbids matching more than one branch, which
	// Schema cannot express, so the merge widens the constraint.
	SchemaChangeOneOf SchemaChangeKind = "one_of"
	// SchemaChangeConst means const became a one-value enum, with the type
	// taken from the value when the node had none.
	SchemaChangeConst SchemaChangeKind = "const"
	// SchemaChangeAllOfMerge means allOf members were merged into the node:
	// properties union by name, required lists union, enums intersect.
	SchemaChangeAllOfMerge SchemaChangeKind = "all_of_merge"
	// SchemaChangeAllOfConflict means a merged allOf member disagreed with the
	// node on a keyword and the node's own value was kept. Both had to hold, so
	// keeping one widens the constraint.
	SchemaChangeAllOfConflict SchemaChangeKind = "all_of_conflict"
	// SchemaChangeTuple means positional items (tuple items or prefixItems)
	// collapsed into one items schema whose anyOf accepts any position.
	SchemaChangeTuple SchemaChangeKind = "tuple"
	// SchemaChangeMalformed means a keyword whose value had the wrong JSON
	// shape, such as items: "x", was dropped so the rest of the schema still
	// converts.
	SchemaChangeMalformed SchemaChangeKind = "malformed"
	// SchemaChangeBoolean means a boolean schema value was rewritten: true
	// became the empty schema (any value), false was dropped because Schema
	// cannot express "no value allowed".
	SchemaChangeBoolean SchemaChangeKind = "boolean_schema"
	// SchemaChangeTypeList means a list of types, such as ["string", "null"],
	// became one anyOf branch per string member, with type-specific keywords
	// moved into their branch.
	SchemaChangeTypeList SchemaChangeKind = "type_list"
	// SchemaChangeDraft means an older-draft keyword took its current form: a
	// draft-4 boolean exclusiveMinimum/exclusiveMaximum became the numeric
	// bound it guarded, or a draft-3 "required": true on a property moved into
	// the parent's required list. Both rewrites keep the exact constraint.
	SchemaChangeDraft SchemaChangeKind = "draft_form"
)

// SchemaChange records one rewrite NormalizeSchema made at a dotted schema
// path, such as "properties.params.items". An empty path is the root. Keys
// lists the keyword names the node had before the rewrite, so a caller's log
// line can show the original shape without logging schema values.
type SchemaChange struct {
	Path string
	Kind SchemaChangeKind
	Keys []string
}

// NormalizeSchema rewrites a decoded JSON Schema map into the keyword subset
// Schema can hold, returning the rewritten copy and the list of rewrites it
// made. Keywords Schema has no field for keep their values in the returned
// map, so a later JSON round trip drops them; the rewrites exist so keywords
// that ARE meaningful (oneOf, const, allOf, type lists, tuple items) survive
// conversion in the closest representable form instead of vanishing.
//
// The input is never modified: the returned map is a copy. Numbers in the
// returned map are json.Number values carrying the exact JSON token, so
// integers above 2^53 are not rounded through float64. A boolean true
// schema value becomes the empty schema (any value), including inside
// anyOf/oneOf branch lists so the alternative it offers is not lost; false
// and malformed keyword values are dropped, which widens the constraint, and
// the server that produced the schema still validates every call. Local
// $ref targets keep resolving: a type-list split does not move a subschema
// that another location in the document references. If the input cannot be
// JSON-encoded it is returned unchanged with no changes reported.
func NormalizeSchema(schema map[string]any) (map[string]any, []SchemaChange) {
	encoded, err := json.Marshal(schema)
	if err != nil {
		return schema, nil
	}
	// Decode with UseNumber so numbers keep their exact JSON token:
	// integers above 2^53 must not silently round through float64, or the
	// normalized const/enum/bound would reject the original value.
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var decoded map[string]any
	if err := decoder.Decode(&decoded); err != nil {
		return schema, nil
	}
	normalizer := &schemaNormalizer{referencedPaths: collectReferencedPaths(decoded)}
	return normalizer.node(decoded, ""), normalizer.changes
}

// schemaNormalizer carries the change log of one NormalizeSchema run.
type schemaNormalizer struct {
	changes []SchemaChange
	// referencedPaths records every JSON-pointer prefix a local $ref in the
	// document targets, so rewrites can avoid moving a subschema that another
	// location still points at. Keys are dotted schema paths.
	referencedPaths map[string]bool
}

// collectReferencedPaths walks a decoded schema and records the dotted-path
// expansion of every local JSON pointer referenced by a $ref, plus every
// ancestor of those pointers (a rewrite may move any node on the way).
func collectReferencedPaths(root map[string]any) map[string]bool {
	refs := map[string]bool{}
	var walk func(node any)
	walk = func(node any) {
		switch v := node.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok && strings.HasPrefix(ref, "#/") {
				refs[dottedPointerPath(ref)] = true
			}
			for _, value := range v {
				walk(value)
			}
		case []any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(root)
	// Mark every ancestor of a referenced path too: moving any ancestor
	// (e.g. splitting options' type list) would also strand the pointer.
	expanded := map[string]bool{}
	for ref := range refs {
		for path := ref; path != ""; {
			expanded[path] = true
			idx := strings.LastIndex(path, ".")
			if idx < 0 {
				break
			}
			path = path[:idx]
		}
	}
	return expanded
}

// dottedPointerPath converts a local JSON pointer like "#/properties/options"
// to the normalizer's dotted path form, keeping array indices as segments
// ("anyOf[0]" stays one segment).
func dottedPointerPath(pointer string) string {
	segments := strings.Split(strings.TrimPrefix(pointer, "#/"), "/")
	parts := make([]string, 0, len(segments))
	for _, seg := range segments {
		seg = strings.ReplaceAll(seg, "~1", "/")
		seg = strings.ReplaceAll(seg, "~0", "~")
		// A numeric segment indexes into the previous list keyword.
		if idx, err := strconv.Atoi(seg); err == nil && len(parts) > 0 {
			parts[len(parts)-1] = parts[len(parts)-1] + "[" + strconv.Itoa(idx) + "]"
			continue
		}
		parts = append(parts, seg)
	}
	return strings.Join(parts, ".")
}

// record appends one change at path. original is the node as it looked before
// the rewrite; only its key names are kept, never values. It may be nil.
func (n *schemaNormalizer) record(path string, kind SchemaChangeKind, original map[string]any) {
	last := len(n.changes) - 1
	if last >= 0 && n.changes[last].Path == path && n.changes[last].Kind == kind {
		// Same path and kind: merge the keyword sets so one rewrite does not
		// hide another's keys (two conflicting keywords reusing one record
		// would otherwise depend on map iteration order).
		if original != nil {
			n.changes[last].Keys = mergeKeyNames(n.changes[last].Keys, original)
		}
		return
	}
	change := SchemaChange{Path: path, Kind: kind}
	if original != nil {
		change.Keys = keyNames(original)
	}
	n.changes = append(n.changes, change)
}

// mergeKeyNames unions the recorded keys with original's keys, sorted.
func mergeKeyNames(recorded []string, original map[string]any) []string {
	set := make(map[string]bool, len(recorded)+len(original))
	for _, key := range recorded {
		set[key] = true
	}
	for key := range original {
		set[key] = true
	}
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// keyNames returns a node's keyword names in order.
func keyNames(node map[string]any) []string {
	keys := make([]string, 0, len(node))
	for key := range node {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// shallowCopy copies one map level, so a change record can keep the node's
// original keyword names while the rewrite mutates the node.
func shallowCopy(node map[string]any) map[string]any {
	out := make(map[string]any, len(node))
	for key, value := range node {
		out[key] = value
	}
	return out
}

// oneKeyword snapshots a node as "the one keyword that mattered", for change
// records whose rewrite removed that keyword before recording.
func oneKeyword(key string, value any) map[string]any {
	return map[string]any{key: value}
}

// node rewrites one decoded schema object. Children are normalized first, so
// allOf members arrive already rewritten and merging them needs no second pass.
func (n *schemaNormalizer) node(node map[string]any, path string) map[string]any {
	n.normalizeObjectMap(node, path, "properties")
	n.normalizeObjectMap(node, path, "$defs")
	n.normalizeItems(node, path)
	n.normalizeAdditionalProperties(node, path)
	n.normalizeBranchList(node, path, "anyOf")
	n.normalizeBranchList(node, path, "oneOf")
	n.rewriteDraftForms(node, path)
	var allOfSnapshot map[string]any
	if node["allOf"] != nil {
		allOfSnapshot = shallowCopy(node)
	}
	allOfMembers := n.takeObjectList(node, path, "allOf")
	if len(allOfMembers) > 0 {
		n.record(path, SchemaChangeAllOfMerge, allOfSnapshot)
	}
	n.mergeAllOf(node, path, allOfMembers)
	n.mergeOneOfIntoAnyOf(node, path)
	n.rewriteConst(node, path)
	n.rewriteTypeList(node, path)
	n.sanitizeKeywords(node, path)
	// Keywords moved into type-list branches escaped the parent's
	// sanitization: a moved keyword with the wrong JSON shape would fail the
	// final Schema decode and lose the whole schema, so each generated branch
	// is sanitized at its own path.
	anyOf, _ := node["anyOf"].([]any)
	for i, raw := range anyOf {
		if branch, ok := raw.(map[string]any); ok && len(branch) > 1 {
			n.sanitizeKeywords(branch, branchPath(joinPath(path, "anyOf"), i))
		}
	}
	return node
}

// joinPath appends a segment to a dotted schema path.
func joinPath(path, segment string) string {
	if path == "" {
		return segment
	}
	return path + "." + segment
}

// normalizeObjectMap normalizes each object value of a name-to-schema keyword
// such as properties or $defs. A boolean true is the schema for any value and
// becomes the empty schema. False and non-schema values cannot be represented
// in Schema; dropping them widens what the input accepts, but keeps the rest
// of the schema instead of failing the whole conversion.
func (n *schemaNormalizer) normalizeObjectMap(node map[string]any, path, key string) {
	schemas, ok := node[key].(map[string]any)
	if !ok {
		if _, exists := node[key]; exists {
			original := node[key]
			delete(node, key)
			n.record(path, SchemaChangeMalformed, oneKeyword(key, original))
		}
		return
	}
	for _, name := range keyNames(schemas) {
		raw := schemas[name]
		childPath := joinPath(path, key+"."+name)
		switch v := raw.(type) {
		case map[string]any:
			if key == "properties" {
				n.rewriteDraftThreeRequired(node, childPath, name, v)
			}
			schemas[name] = n.node(v, childPath)
		case bool:
			n.record(childPath, SchemaChangeBoolean, nil)
			if !v {
				delete(schemas, name)
				continue
			}
			schemas[name] = map[string]any{}
		default:
			delete(schemas, name)
			n.record(childPath, SchemaChangeMalformed, nil)
		}
	}
}

// normalizeItems rewrites the items keyword. Map form is normalized in place.
// Tuple form (items as a list) and prefixItems describe positions, which
// Schema cannot express, so the positions collapse into one items schema
// whose anyOf accepts any position; this widens the constraint but keeps
// every position's type visible to the model. When the tuple's trailing
// items are unrestricted (items: true, or items absent) the tail accepts any
// value, so the collapsed schema must stay unconstrained rather than apply
// the prefix constraints to the tail. Boolean or malformed items are dropped:
// false (only the empty array) has no representable form.
func (n *schemaNormalizer) normalizeItems(node map[string]any, path string) {
	prefix := n.takeObjectList(node, path, "prefixItems")
	raw := node["items"]
	itemsPath := joinPath(path, "items")
	unrestrictedTail := false
	switch v := raw.(type) {
	case bool:
		unrestrictedTail = v
		// items: false means only the empty array, which Schema cannot express;
		// items: true allows anything, which the empty schema already says.
		delete(node, "items")
		if !v {
			n.record(itemsPath, SchemaChangeBoolean, oneKeyword("items", raw))
		}
	case map[string]any:
		node["items"] = n.node(v, itemsPath)
	case []any:
		positions := n.normalizedObjects(v, itemsPath)
		if len(positions) == 0 {
			delete(node, "items")
			n.record(itemsPath, SchemaChangeMalformed, oneKeyword("items", raw))
		} else {
			node["items"] = map[string]any{"anyOf": positions}
			n.record(itemsPath, SchemaChangeTuple, oneKeyword("items", raw))
		}
	case nil:
		// No explicit tail schema.
	default:
		delete(node, "items")
		n.record(itemsPath, SchemaChangeMalformed, oneKeyword("items", raw))
	}
	if len(prefix) == 0 {
		return
	}

	if unrestrictedTail {
		// The prefix constrains its positions, but the tail accepts any value:
		// keep the prefix visible as an anyOf choice beside an unconstrained
		// items schema, which the final decode represents as the empty schema.
		delete(node, "items")
		existing, _ := node["anyOf"].([]any)
		node["anyOf"] = append(existing, map[string]any{
			"items": map[string]any{"anyOf": prefix},
		}, map[string]any{})
		n.record(itemsPath, SchemaChangeTuple, map[string]any{"prefixItems": prefix})
		return
	}
	if tail, ok := node["items"].(map[string]any); ok && len(tail) > 0 {
		// A closed tail schema applies to every trailing position; include it
		// as one more alternative so its constraint is not lost.
		node["items"] = map[string]any{"anyOf": append(prefix, tail)}
	} else {
		node["items"] = map[string]any{"anyOf": prefix}
	}
	n.record(itemsPath, SchemaChangeTuple, map[string]any{"prefixItems": prefix})
}

// normalizeAdditionalProperties keeps boolean values, normalizes the schema
// object form, and drops malformed values.
func (n *schemaNormalizer) normalizeAdditionalProperties(node map[string]any, path string) {
	switch v := node["additionalProperties"].(type) {
	case map[string]any:
		node["additionalProperties"] = n.node(v, joinPath(path, "additionalProperties"))
	case bool:
	default:
		if raw, exists := node["additionalProperties"]; exists {
			delete(node, "additionalProperties")
			n.record(joinPath(path, "additionalProperties"), SchemaChangeMalformed, oneKeyword("additionalProperties", raw))
		}
	}
}

// normalizeBranchList normalizes each object branch of an anyOf or oneOf
// keyword and drops branches that are not schema objects. A boolean true
// branch means any value and becomes the empty schema so the alternative it
// offers survives; false and other non-object entries are dropped, and the
// rewrite is reported for the shape it actually had.
func (n *schemaNormalizer) normalizeBranchList(node map[string]any, path, key string) {
	raw, ok := node[key].([]any)
	if !ok {
		if original, exists := node[key]; exists {
			delete(node, key)
			n.record(joinPath(path, key), SchemaChangeMalformed, oneKeyword(key, original))
		}
		return
	}
	branches := make([]any, 0, len(raw))
	dropped := false
	droppedBooleans := false
	for i, entry := range raw {
		switch v := entry.(type) {
		case map[string]any:
			branches = append(branches, n.node(v, branchPath(joinPath(path, key), i)))
		case bool:
			if v {
				branches = append(branches, map[string]any{})
			} else {
				dropped = true
			}
			droppedBooleans = true
		default:
			if entry != nil {
				dropped = true
			}
		}
	}
	if dropped {
		if droppedBooleans {
			n.record(joinPath(path, key), SchemaChangeBoolean, oneKeyword(key, raw))
		}
		if !onlyDroppedBooleans(raw) {
			n.record(joinPath(path, key), SchemaChangeMalformed, oneKeyword(key, raw))
		}
	}
	if len(branches) == 0 {
		delete(node, key)
		return
	}
	node[key] = branches
}

// onlyDroppedBooleans reports whether every non-object entry of list is a
// boolean, so a dropped entry can be classified as a boolean-schema rewrite
// rather than malformed.
func onlyDroppedBooleans(list []any) bool {
	for _, entry := range list {
		if _, ok := entry.(map[string]any); ok {
			continue
		}
		if _, ok := entry.(bool); !ok {
			return false
		}
	}
	return true
}

// takeObjectList removes key from node and returns its object entries,
// normalized. A present but non-list value is malformed.
func (n *schemaNormalizer) takeObjectList(node map[string]any, path, key string) []any {
	raw, exists := node[key]
	delete(node, key)
	list, ok := raw.([]any)
	if !ok {
		if exists {
			n.record(joinPath(path, key), SchemaChangeMalformed, oneKeyword(key, raw))
		}
		return nil
	}
	return n.normalizedObjects(list, joinPath(path, key))
}

// normalizedObjects returns the schema-object entries of list, normalized.
func (n *schemaNormalizer) normalizedObjects(list []any, path string) []any {
	out := make([]any, 0, len(list))
	for i, raw := range list {
		if m, ok := raw.(map[string]any); ok {
			out = append(out, n.node(m, branchPath(path, i)))
		}
	}
	return out
}

// branchPath names one branch of a schema list keyword.
func branchPath(path string, i int) string {
	return path + "[" + strconv.Itoa(i) + "]"
}

// mergeAllOf folds every allOf member into the node. All members must hold,
// and members disagreeing on a keyword cannot both be written into one
// schema, so the node's own keyword wins; that choice widens the constraint
// but never fails the schema. Properties merge by name, required lists union
// and enum lists intersect, which are exact for allOf semantics.
func (n *schemaNormalizer) mergeAllOf(node map[string]any, path string, members []any) {
	for _, raw := range members {
		member, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		n.mergeSchemaInto(node, path, member)
	}
}

// lowerBoundKeyword and upperBoundKeyword are the numeric keywords where an
// allOf merge keeps the stricter of two values, which is exact.
var (
	lowerBoundKeyword = map[string]bool{"minimum": true, "exclusiveMinimum": true, "minLength": true, "minItems": true, "minProperties": true}
	upperBoundKeyword = map[string]bool{"maximum": true, "exclusiveMaximum": true, "maxLength": true, "maxItems": true, "maxProperties": true}
)

// annotationKeyword lists keywords that describe a schema without limiting its
// values, so two different values never conflict.
var annotationKeyword = map[string]bool{"description": true, "title": true, "default": true, "examples": true, "$comment": true}

// mergeSchemaInto merges one normalized allOf member into dst.
func (n *schemaNormalizer) mergeSchemaInto(dst map[string]any, path string, member map[string]any) {
	for key, value := range member {
		switch {
		case key == "properties":
			n.mergeProperties(dst, path, value)
		case key == "required":
			dst["required"] = unionRequired(dst["required"], value)
		case key == "enum":
			if existing, ok := dst["enum"]; ok {
				dst["enum"] = intersectEnums(existing, value)
				continue
			}
			dst[key] = value
		case lowerBoundKeyword[key]:
			dst[key] = pickStricterNumber(dst[key], value, math.Max)
		case upperBoundKeyword[key]:
			dst[key] = pickStricterNumber(dst[key], value, math.Min)
		case annotationKeyword[key]:
			// Two annotations never conflict: the node's own text wins, and
			// a member's fills in when the node has none.
			if _, exists := dst[key]; !exists {
				dst[key] = value
			}
		default:
			existing, exists := dst[key]
			if !exists {
				dst[key] = value
				continue
			}
			if !reflect.DeepEqual(existing, value) {
				n.record(path, SchemaChangeAllOfConflict, oneKeyword(key, existing))
			}
		}
	}
}

// pickStricterNumber applies pick to two allOf-bound numbers, or keeps the
// existing one when the incoming value is not a number.
// pickStricterNumber keeps the operand whose float64 value pick selects,
// preserving the winning operand's original representation so an exact
// json.Number token above 2^53 survives the merge instead of rounding.
func pickStricterNumber(existing, incoming any, pick func(float64, float64) float64) any {
	x, okX := jsonNumber(existing)
	if !okX {
		return incoming
	}
	y, okY := jsonNumber(incoming)
	if !okY {
		return existing
	}
	if pick(x, y) == x {
		return existing
	}
	return incoming
}

// jsonNumber reads a decoded JSON number for ordering. A whole-number
// json.Number is parsed exactly when it fits a float64; otherwise it compares
// by its big.Rat magnitude so bounds above 2^53 keep the stricter value.
func jsonNumber(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return f, true
		}
	}
	return 0, false
}

// mergeProperties unions the member's properties into dst's, by name. Two
// different schemas for the same name become an anyOf choice: both must hold
// and one schema cannot say that, so the choice widens while keeping both
// types visible.
func (n *schemaNormalizer) mergeProperties(dst map[string]any, path string, value any) {
	incoming, ok := value.(map[string]any)
	if !ok {
		return
	}
	existing, _ := dst["properties"].(map[string]any)
	if existing == nil {
		existing = map[string]any{}
	}
	for name, prop := range incoming {
		current, exists := existing[name]
		if !exists || reflect.DeepEqual(current, prop) {
			existing[name] = prop
			continue
		}
		existing[name] = map[string]any{"anyOf": []any{current, prop}}
		n.record(path, SchemaChangeAllOfConflict, nil)
	}
	dst["properties"] = existing
}

// unionRequired returns the sorted union of two required lists. Members are
// normalized but their required entries were not yet filtered to strings, so
// non-strings are skipped. Sorting keeps the result stable no matter which
// allOf member listed a name.
func unionRequired(existing, value any) []any {
	seen := map[string]bool{}
	for _, list := range []any{existing, value} {
		names, _ := list.([]any)
		for _, name := range names {
			if s, ok := name.(string); ok {
				seen[s] = true
			}
		}
	}
	out := make([]any, 0, len(seen))
	for _, name := range keyNamesBool(seen) {
		out = append(out, name)
	}
	return out
}

// keyNamesBool returns a set's keys in order.
func keyNamesBool(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// intersectEnums keeps the values both enum lists contain, in the node's
// order. allOf requires both, so the intersection is exact. A non-list member
// enum leaves the node's list untouched.
// intersectEnums returns the values present in both lists. A malformed
// left operand is treated as absent so a valid member enum survives an
// allOf merge; a malformed right operand keeps the left one unchanged.
func intersectEnums(existing, value any) any {
	left, leftOK := existing.([]any)
	right, ok := value.([]any)
	if !ok {
		return existing
	}
	if !leftOK {
		return right
	}
	out := make([]any, 0, len(left))
	for _, item := range left {
		for _, other := range right {
			if reflect.DeepEqual(item, other) {
				out = append(out, item)
				break
			}
		}
	}
	return out
}

// mergeOneOfIntoAnyOf folds oneOf branches into anyOf. The two keywords differ
// only in that oneOf forbids matching more than one branch, which Schema cannot
// express. With no sibling anyOf the oneOf branches become anyOf branches
// unchanged. With both keywords present, a value must satisfy one anyOf branch
// AND one oneOf branch, so simply appending both lists would admit values
// neither keyword allowed: each oneOf branch is intersected with the anyOf
// branch it can pair with (same declared type, or either side untyped), and
// pairs whose types are incompatible are dropped because no value could match
// both. Branch-level keyword merging keeps the narrower constraint of each
// pair where both carry one.
func (n *schemaNormalizer) mergeOneOfIntoAnyOf(node map[string]any, path string) {
	oneOf, ok := node["oneOf"].([]any)
	if !ok {
		return
	}
	original := shallowCopy(node)
	delete(node, "oneOf")
	existing, hasAnyOf := node["anyOf"].([]any)
	if !hasAnyOf || len(existing) == 0 {
		node["anyOf"] = oneOf
		n.record(path, SchemaChangeOneOf, original)
		return
	}
	merged := make([]any, 0, len(oneOf))
	allPaired := true
	for _, oneRaw := range oneOf {
		one, ok := oneRaw.(map[string]any)
		if !ok {
			allPaired = false
			continue
		}
		paired := false
		for _, anyRaw := range existing {
			anyBranch, ok := anyRaw.(map[string]any)
			if !ok {
				continue
			}
			oneType, _ := one["type"].(string)
			anyType, _ := anyBranch["type"].(string)
			if oneType != "" && anyType != "" && oneType != anyType {
				// No value can satisfy branches of different declared types.
				continue
			}
			pair := shallowCopy(one)
			for key, value := range anyBranch {
				if key == "type" {
					continue
				}
				if cur, exists := pair[key]; exists {
					pair[key] = intersectKeywordValues(key, cur, value)
				} else {
					pair[key] = value
				}
			}
			merged = append(merged, pair)
			paired = true
			break
		}
		if !paired {
			allPaired = false
		}
	}
	if !allPaired {
		// Some oneOf branch cannot be paired, so the exact intersection is
		// not representable: Schema cannot express an empty alternative set,
		// and keeping only the paired subset would silently invent a new,
		// narrower contract. Fall back to the widening union of both lists.
		node["anyOf"] = append(existing, oneOf...)
		n.record(path, SchemaChangeOneOf, original)
		return
	}
	node["anyOf"] = merged
	n.record(path, SchemaChangeOneOf, original)
}

// intersectKeywordValues keeps the narrower of two keyword values on a paired
// oneOf/anyOf branch: numeric bounds keep the stricter side (both must hold),
// and any other shared keyword keeps the oneOf branch's own value, which was
// already normalized and whose enum/const rewrites ran first.
func intersectKeywordValues(key string, existing, incoming any) any {
	if lowerBoundKeyword[key] {
		return pickStricterNumber(existing, incoming, math.Max)
	}
	if upperBoundKeyword[key] {
		return pickStricterNumber(existing, incoming, math.Min)
	}
	if existing == nil || reflect.DeepEqual(existing, incoming) {
		return incoming
	}
	return existing
}

// rewriteConst rewrites const as a one-value enum: the two are the same
// constraint. A valid sibling enum is intersected with the singleton so the
// result keeps exactly the values both allow; a malformed sibling enum is
// replaced by the singleton rather than silently widening it. The type comes
// from the const value when the node has none, so a const-only node stays
// typed.
func (n *schemaNormalizer) rewriteConst(node map[string]any, path string) {
	value, ok := node["const"]
	if !ok {
		return
	}
	original := shallowCopy(node)
	delete(node, "const")
	existing, hasEnum := node["enum"]
	_, existingIsList := existing.([]any)
	switch {
	case !hasEnum || !existingIsList:
		node["enum"] = []any{value}
	default:
		node["enum"] = intersectEnums(existing, []any{value})
	}
	if _, has := node["type"]; !has {
		if t := jsonTypeOf(value); t != "" {
			node["type"] = t
		}
	}
	n.record(path, SchemaChangeConst, original)
}

// jsonTypeOf returns the JSON Schema type of a decoded JSON value. A whole
// number is an integer: JSON has one number type, but JSON Schema and Schema
// distinguish whole-valued numbers.
func jsonTypeOf(value any) string {
	switch v := value.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64:
		if v == math.Trunc(v) {
			return "integer"
		}
		return "number"
	case json.Number:
		// An exact token: whole numbers are integers, the rest numbers.
		if _, err := strconv.ParseInt(v.String(), 10, 64); err == nil {
			return "integer"
		}
		if f, err := v.Float64(); err == nil && f == math.Trunc(f) {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case nil:
		return "null"
	}
	return ""
}

// rewriteDraftForms upgrades older-draft keywords to their current form so a
// schema declared against draft-3 or draft-4 keeps its exact meaning. A
// draft-4 boolean exclusiveMinimum: true moves the guarded minimum across,
// and false just disappears; a draft-3 "required": true on a property joins
// the node's required list. The draft forms would otherwise fail Schema
// decoding (the boolean) or silently stop requiring the property.
func (n *schemaNormalizer) rewriteDraftForms(node map[string]any, path string) {
	original := shallowCopy(node)
	draftFour := false
	for exclusive, bound := range map[string]string{"exclusiveMinimum": "minimum", "exclusiveMaximum": "maximum"} {
		flag, ok := node[exclusive].(bool)
		if !ok {
			continue
		}
		draftFour = true
		delete(node, exclusive)
		if !flag {
			continue
		}
		if value, exists := node[bound]; exists {
			node[exclusive] = value
			delete(node, bound)
		}
	}
	if draftFour {
		n.record(path, SchemaChangeDraft, original)
	}
}

// rewriteDraftThreeRequired moves a draft-3 "required": true from a property
// schema into the parent's required list, keeping every name already there.
// It runs where the property's context is visible, because a boolean required
// anywhere else, such as on an items schema, is malformed instead. A
// "required": false just disappears, which is what false already means.
func (n *schemaNormalizer) rewriteDraftThreeRequired(node map[string]any, childPath, name string, child map[string]any) {
	flag, isBool := child["required"].(bool)
	if !isBool {
		return
	}
	n.record(childPath, SchemaChangeDraft, shallowCopy(child))
	delete(child, "required")
	if !flag {
		return
	}
	required, _ := node["required"].([]any)
	for _, item := range required {
		if item == name {
			return
		}
	}
	node["required"] = append(append([]any{}, required...), name)
}

// keywordsForSchemaType lists the keywords that constrain only one JSON type.
// They move into that type's branch when a type list is split, so a node
// mixing "array" and "string" does not leave items beside a string branch.
var keywordsForSchemaType = map[string][]string{
	"array":   {"items", "prefixItems", "minItems", "maxItems", "uniqueItems"},
	"object":  {"properties", "required", "additionalProperties", "minProperties", "maxProperties"},
	"string":  {"pattern", "format", "minLength", "maxLength"},
	"number":  {"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"},
	"integer": {"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"},
}

// typeSpecificKeyword is the set of every keyword in keywordsForSchemaType.
var typeSpecificKeyword = func() map[string]bool {
	out := map[string]bool{}
	for _, keys := range keywordsForSchemaType {
		for _, key := range keys {
			out[key] = true
		}
	}
	return out
}()

// childSchemaKeywords are type-specific keywords whose values are subschemas
// (or maps/lists of them). When the document references a path inside such a
// keyword's value, the keyword is copied into the branch instead of moved so
// the $ref target stays resolvable at its original location.
var childSchemaKeywords = map[string]bool{
	"items": true, "prefixItems": true, "properties": true, "additionalProperties": true,
}

// rewriteTypeList rewrites a type list, such as ["string", "null"], as anyOf
// branches, one per type, appended after any existing anyOf branches. With
// several types, each branch receives the keywords that belong to its type,
// and keywords owned by types the list does not contain are dropped, since no
// value of a listed type could ever satisfy them. Scalar keywords move into
// the branch; a child-schema keyword moves too unless a local $ref targets a
// path inside its value, in which case the original is kept (and copied into
// the branch) so the pointer stays resolvable. With a single type the node's
// keywords stay in place. Members that are not type-name strings are ignored.
func (n *schemaNormalizer) rewriteTypeList(node map[string]any, path string) {
	raw, ok := node["type"].([]any)
	if !ok {
		return
	}
	var names []string
	for _, item := range raw {
		if name, ok := item.(string); ok {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		delete(node, "type")
		n.record(path, SchemaChangeMalformed, oneKeyword("type", raw))
		return
	}
	original := shallowCopy(node)
	delete(node, "type")
	branches := make([]any, 0, len(names))
	claimed := map[string]bool{}
	for _, name := range names {
		branch := map[string]any{"type": name}
		if len(names) > 1 {
			for _, key := range keywordsForSchemaType[name] {
				if value, exists := node[key]; exists {
					branch[key] = value
					claimed[key] = true
				}
			}
		}
		branches = append(branches, branch)
	}
	for key := range claimed {
		if childSchemaKeywords[key] && n.referencedPaths[joinPath(path, key)] {
			// A local $ref targets a path inside this keyword's value; keep
			// the original so the pointer stays resolvable.
			continue
		}
		delete(node, key)
	}
	if len(names) > 1 {
		// A keyword owned by a type the list does not contain can never apply;
		// leaving it beside the branches would let it survive as orphan data.
		// Copied child-schema keywords stay: they keep their $ref targets.
		for key := range typeSpecificKeyword {
			if !claimed[key] {
				delete(node, key)
			}
		}
	}
	existing, _ := node["anyOf"].([]any)
	node["anyOf"] = append(existing, branches...)
	n.record(path, SchemaChangeTypeList, original)
}

// keywordValueShape lists, for each keyword Schema holds as a typed field,
// the JSON shape its value must have to survive decoding. A value of another
// shape would fail the whole conversion, so sanitize drops just the keyword.
var keywordValueShape = map[string]func(any) bool{
	"type":             func(v any) bool { _, ok := v.(string); return ok },
	"description":      isStringValue,
	"format":           isStringValue,
	"pattern":          isStringValue,
	"$ref":             isStringValue,
	"minimum":          isNumberValue,
	"maximum":          isNumberValue,
	"exclusiveMinimum": isNumberValue,
	"exclusiveMaximum": isNumberValue,
	"minLength":        isCountValue,
	"maxLength":        isCountValue,
}

// isStringValue reports whether v is a JSON string.
func isStringValue(v any) bool { _, ok := v.(string); return ok }

// isNumberValue reports whether v is a JSON number, keeping the exact token
// for json.Number values.
func isNumberValue(v any) bool {
	switch v.(type) {
	case float64, json.Number:
		return true
	}
	return false
}

// isCountValue reports whether v is a whole, non-negative JSON number, which
// Schema stores as an unsigned integer.
func isCountValue(v any) bool {
	switch n := v.(type) {
	case float64:
		return n >= 0 && n == math.Trunc(n)
	case json.Number:
		f, err := n.Float64()
		return err == nil && f >= 0 && f == math.Trunc(f)
	}
	return false
}

// sanitizeKeywords drops keywords whose value shape would fail Schema
// decoding, and filters required to its string entries. A schema with a
// malformed keyword keeps every other keyword instead of failing the whole
// conversion.
func (n *schemaNormalizer) sanitizeKeywords(node map[string]any, path string) {
	for key, valid := range keywordValueShape {
		value, exists := node[key]
		if !exists || valid(value) {
			continue
		}
		delete(node, key)
		n.record(joinPath(path, key), SchemaChangeMalformed, oneKeyword(key, value))
	}
	if value, exists := node["enum"]; exists {
		if _, ok := value.([]any); !ok {
			delete(node, "enum")
			n.record(joinPath(path, "enum"), SchemaChangeMalformed, oneKeyword("enum", value))
		}
	}
	required, exists := node["required"]
	if !exists {
		return
	}
	list, ok := required.([]any)
	if !ok {
		delete(node, "required")
		n.record(joinPath(path, "required"), SchemaChangeMalformed, oneKeyword("required", required))
		return
	}
	names := make([]any, 0, len(list))
	for _, item := range list {
		if _, ok := item.(string); ok {
			names = append(names, item)
			continue
		}
		n.record(joinPath(path, "required"), SchemaChangeMalformed, oneKeyword("required", required))
	}
	node["required"] = names
}
