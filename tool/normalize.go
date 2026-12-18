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
	normalizer := &schemaNormalizer{referencedPointers: collectReferencedPointers(decoded)}
	out := normalizer.node(decoded, "", "#")
	applyPointerShifts(out, normalizer.pointerShifts)
	normalizer.pruneUnreferencedRetainedAllOfs(out)
	return out, normalizer.changes
}

type retainedAllOf struct {
	node     map[string]any
	allOfPtr string
}

// schemaNormalizer carries the change log of one NormalizeSchema run.
type schemaNormalizer struct {
	changes []SchemaChange
	// referencedPointers records every RFC 6901 JSON Pointer prefix a local
	// $ref in the document targets, so rewrites can preserve referenced
	// subschemas at their original locations.
	referencedPointers map[string]bool
	// pointerShifts records ordered batches of oldPointer -> newPointer prefix
	// rewrites produced when subschemas move across list indices or keywords.
	pointerShifts  []map[string]string
	retainedAllOfs []retainedAllOf
}

// literalDataKeyword lists JSON Schema keywords whose values are literal JSON
// instance data rather than subschemas, so "$ref" keys inside them must never
// be collected or rewritten as schema references.
var literalDataKeyword = map[string]bool{
	"enum":     true,
	"const":    true,
	"default":  true,
	"examples": true,
}

// schemaMapContainerKeyword lists JSON Schema keywords whose map values map
// arbitrary names (such as property or definition names, including names like
// "default" or "enum") to child schema nodes.
var schemaMapContainerKeyword = map[string]bool{
	"properties":        true,
	"$defs":             true,
	"definitions":       true,
	"patternProperties": true,
	"dependentSchemas":  true,
}

func walkSchemaNodes(root map[string]any, visit func(schemaNode map[string]any)) {
	var walkValue func(val any)
	var walkSchema func(node map[string]any)
	walkValue = func(val any) {
		switch v := val.(type) {
		case map[string]any:
			walkSchema(v)
		case []any:
			for _, item := range v {
				walkValue(item)
			}
		}
	}
	walkSchema = func(node map[string]any) {
		if node == nil {
			return
		}
		visit(node)
		for key, child := range node {
			if literalDataKeyword[key] {
				continue
			}
			if schemaMapContainerKeyword[key] {
				if entries, ok := child.(map[string]any); ok {
					for _, sub := range entries {
						if subMap, ok := sub.(map[string]any); ok {
							walkSchema(subMap)
						}
					}
				}
				continue
			}
			walkValue(child)
		}
	}
	walkSchema(root)
}

// collectReferencedPointers walks schema nodes in root and records every local
// JSON Pointer referenced by a $ref, plus every ancestor pointer prefix.
func collectReferencedPointers(root map[string]any) map[string]bool {
	expanded := map[string]bool{}
	walkSchemaNodes(root, func(node map[string]any) {
		ref, ok := node["$ref"].(string)
		if !ok || !strings.HasPrefix(ref, "#/") {
			return
		}
		markPointerAndAncestors(expanded, ref)
	})
	return expanded
}

func markPointerAndAncestors(dst map[string]bool, ref string) {
	for ptr := ref; strings.HasPrefix(ptr, "#/"); {
		dst[ptr] = true
		idx := strings.LastIndex(ptr, "/")
		if idx <= 1 {
			break
		}
		ptr = ptr[:idx]
	}
}

func (n *schemaNormalizer) recordShiftBatch(shifts map[string]string) {
	if len(shifts) == 0 {
		return
	}
	for from, to := range shifts {
		if n.referencedPointers[from] {
			markPointerAndAncestors(n.referencedPointers, to)
		}
	}
	n.pointerShifts = append(n.pointerShifts, shifts)
}

func (n *schemaNormalizer) pruneUnreferencedRetainedAllOfs(root map[string]any) {
	if len(n.retainedAllOfs) == 0 {
		return
	}
	liveRefs := collectReferencedPointers(root)
	for _, entry := range n.retainedAllOfs {
		if !liveRefs[entry.allOfPtr] {
			delete(entry.node, "allOf")
		}
	}
}

// escapePointerSegment encodes one RFC 6901 JSON Pointer reference token.
func escapePointerSegment(seg string) string {
	seg = strings.ReplaceAll(seg, "~", "~0")
	return strings.ReplaceAll(seg, "/", "~1")
}

// joinPointer appends one segment to an RFC 6901 JSON Pointer fragment.
func joinPointer(ptr, seg string) string {
	return ptr + "/" + escapePointerSegment(seg)
}

// applyPointerShifts updates local $ref strings across schema nodes in root
// for each recorded batch of pointer-prefix rewrites, skipping literal data
// keywords such as default, const, enum, and examples.
func applyPointerShifts(root map[string]any, shifts []map[string]string) {
	if len(shifts) == 0 {
		return
	}
	walkSchemaNodes(root, func(node map[string]any) {
		if ref, ok := node["$ref"].(string); ok && strings.HasPrefix(ref, "#/") {
			node["$ref"] = rewritePointer(ref, shifts)
		}
	})
}

func rewritePointer(ref string, shifts []map[string]string) string {
	for _, batch := range shifts {
		for from, to := range batch {
			if ref == from {
				ref = to
				break
			}
			if strings.HasPrefix(ref, from+"/") {
				ref = to + ref[len(from):]
				break
			}
		}
	}
	return ref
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
func (n *schemaNormalizer) node(node map[string]any, path, ptr string) map[string]any {
	n.normalizeObjectMap(node, path, ptr, "properties")
	n.normalizeObjectMap(node, path, ptr, "$defs")
	n.normalizeItems(node, path, ptr)
	n.normalizeAdditionalProperties(node, path, ptr)
	n.normalizeBranchList(node, path, ptr, "anyOf")
	n.normalizeBranchList(node, path, ptr, "oneOf")
	n.rewriteDraftForms(node, path)
	var allOfSnapshot map[string]any
	if node["allOf"] != nil {
		allOfSnapshot = shallowCopy(node)
	}
	allOfMembers := n.takeAllOfMembers(node, path, ptr)
	if len(allOfMembers) > 0 {
		n.record(path, SchemaChangeAllOfMerge, allOfSnapshot)
	}
	n.mergeAllOf(node, path, ptr, allOfMembers)
	n.mergeOneOfIntoAnyOf(node, path, ptr)
	n.rewriteConst(node, path)
	n.rewriteTypeList(node, path, ptr)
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
func (n *schemaNormalizer) normalizeObjectMap(node map[string]any, path, ptr, key string) {
	schemas, ok := node[key].(map[string]any)
	if !ok {
		if _, exists := node[key]; exists {
			original := node[key]
			delete(node, key)
			n.record(path, SchemaChangeMalformed, oneKeyword(key, original))
		}
		return
	}
	mapPtr := joinPointer(ptr, key)
	for _, name := range keyNames(schemas) {
		raw := schemas[name]
		childPath := joinPath(path, key+"."+name)
		childPtr := joinPointer(mapPtr, name)
		switch v := raw.(type) {
		case map[string]any:
			if key == "properties" {
				n.rewriteDraftThreeRequired(node, childPath, name, v)
			}
			schemas[name] = n.node(v, childPath, childPtr)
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
// items are unrestricted (items: true, items: {}, or items absent) the tail
// accepts any value, so an unconstrained alternative joins items.anyOf
// without touching any sibling anyOf on the array node. Boolean or malformed
// items are dropped: false (closed tail or empty array) has no standalone
// representable form, while for prefixItems it keeps the closed position union.
func (n *schemaNormalizer) normalizeItems(node map[string]any, path, ptr string) {
	raw := node["items"]
	itemsPath := joinPath(path, "items")
	itemsPtr := joinPointer(ptr, "items")
	targetAnyOfPtr := joinPointer(itemsPtr, "anyOf")
	closedTail := false
	switch v := raw.(type) {
	case bool:
		closedTail = !v
		delete(node, "items")
		if !v {
			n.record(itemsPath, SchemaChangeBoolean, oneKeyword("items", raw))
		}
	case map[string]any:
		node["items"] = n.node(v, itemsPath, itemsPtr)
	case []any:
		positions, tupleShifts := n.normalizedObjectsToTarget(v, itemsPath, itemsPtr, targetAnyOfPtr)
		if len(positions) == 0 {
			delete(node, "items")
			n.record(itemsPath, SchemaChangeMalformed, oneKeyword("items", raw))
		} else {
			positions = n.appendLegacyTupleTail(node, path, ptr, targetAnyOfPtr, positions, tupleShifts)
			n.recordShiftBatch(tupleShifts)
			node["items"] = map[string]any{"anyOf": positions}
			n.record(itemsPath, SchemaChangeTuple, oneKeyword("items", raw))
		}
	case nil:
	default:
		delete(node, "items")
		n.record(itemsPath, SchemaChangeMalformed, oneKeyword("items", raw))
	}

	prefix, prefixShifts := n.takeObjectListToTarget(node, path, ptr, "prefixItems", targetAnyOfPtr)
	if len(prefix) == 0 {
		return
	}

	if closedTail {
		node["items"] = map[string]any{"anyOf": prefix}
	} else if tail, ok := node["items"].(map[string]any); ok {
		n.recordShiftBatch(map[string]string{
			itemsPtr: joinPointer(targetAnyOfPtr, strconv.Itoa(len(prefix))),
		})
		node["items"] = map[string]any{"anyOf": append(prefix, tail)}
	} else {
		node["items"] = map[string]any{"anyOf": append(prefix, map[string]any{})}
	}
	n.recordShiftBatch(prefixShifts)
	n.record(itemsPath, SchemaChangeTuple, map[string]any{"prefixItems": prefix})
}

func (n *schemaNormalizer) appendLegacyTupleTail(
	node map[string]any,
	path, ptr, targetAnyOfPtr string,
	positions []any,
	shifts map[string]string,
) []any {
	rawAdd, hasAdd := node["additionalItems"]
	delete(node, "additionalItems")
	if !hasAdd {
		return append(positions, map[string]any{})
	}
	switch tail := rawAdd.(type) {
	case bool:
		if tail {
			return append(positions, map[string]any{})
		}
		return positions
	case map[string]any:
		addPtr := joinPointer(ptr, "additionalItems")
		normTail := n.node(tail, joinPath(path, "additionalItems"), addPtr)
		shifts[addPtr] = joinPointer(targetAnyOfPtr, strconv.Itoa(len(positions)))
		return append(positions, normTail)
	default:
		n.record(joinPath(path, "additionalItems"), SchemaChangeMalformed, oneKeyword("additionalItems", rawAdd))
		return append(positions, map[string]any{})
	}
}

// normalizeAdditionalProperties keeps boolean values, normalizes the schema
// object form, and drops malformed values.
func (n *schemaNormalizer) normalizeAdditionalProperties(node map[string]any, path, ptr string) {
	switch v := node["additionalProperties"].(type) {
	case map[string]any:
		node["additionalProperties"] = n.node(v, joinPath(path, "additionalProperties"), joinPointer(ptr, "additionalProperties"))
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
func (n *schemaNormalizer) normalizeBranchList(node map[string]any, path, ptr, key string) {
	raw, ok := node[key].([]any)
	if !ok {
		if original, exists := node[key]; exists {
			delete(node, key)
			n.record(joinPath(path, key), SchemaChangeMalformed, oneKeyword(key, original))
		}
		return
	}
	listPath := joinPath(path, key)
	listPtr := joinPointer(ptr, key)
	branches := make([]any, 0, len(raw))
	shifts := map[string]string{}
	sawBoolean := false
	sawMalformed := false
	for i, entry := range raw {
		oldElemPtr := joinPointer(listPtr, strconv.Itoa(i))
		switch v := entry.(type) {
		case map[string]any:
			newIdx := len(branches)
			branches = append(branches, n.node(v, branchPath(listPath, i), oldElemPtr))
			if newIdx != i {
				shifts[oldElemPtr] = joinPointer(listPtr, strconv.Itoa(newIdx))
			}
		case bool:
			sawBoolean = true
			if v {
				newIdx := len(branches)
				branches = append(branches, map[string]any{})
				if newIdx != i {
					shifts[oldElemPtr] = joinPointer(listPtr, strconv.Itoa(newIdx))
				}
			}
		default:
			sawMalformed = true
		}
	}
	if len(shifts) > 0 {
		n.recordShiftBatch(shifts)
	}
	if sawBoolean {
		n.record(listPath, SchemaChangeBoolean, oneKeyword(key, raw))
	}
	if sawMalformed {
		n.record(listPath, SchemaChangeMalformed, oneKeyword(key, raw))
	}
	if len(branches) == 0 {
		delete(node, key)
		return
	}
	node[key] = branches
}

type indexedSchemaMember struct {
	ptr    string
	schema map[string]any
}

func (n *schemaNormalizer) takeAllOfMembers(node map[string]any, path, ptr string) []indexedSchemaMember {
	raw, exists := node["allOf"]
	delete(node, "allOf")
	list, ok := raw.([]any)
	if !ok {
		if exists {
			n.record(joinPath(path, "allOf"), SchemaChangeMalformed, oneKeyword("allOf", raw))
		}
		return nil
	}
	allOfPath := joinPath(path, "allOf")
	allOfPtr := joinPointer(ptr, "allOf")
	members := make([]indexedSchemaMember, 0, len(list))
	var retained []any
	retain := n.referencedPointers[allOfPtr]
	shifts := map[string]string{}
	for i, item := range list {
		oldElemPtr := joinPointer(allOfPtr, strconv.Itoa(i))
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		norm := n.node(m, branchPath(allOfPath, i), oldElemPtr)
		elemPtr := oldElemPtr
		if retain {
			newIdx := len(retained)
			retained = append(retained, norm)
			if newIdx != i {
				elemPtr = joinPointer(allOfPtr, strconv.Itoa(newIdx))
				shifts[oldElemPtr] = elemPtr
			}
		}
		members = append(members, indexedSchemaMember{ptr: elemPtr, schema: norm})
	}
	if retain && len(retained) > 0 {
		n.recordShiftBatch(shifts)
		node["allOf"] = retained
		n.retainedAllOfs = append(n.retainedAllOfs, retainedAllOf{node: node, allOfPtr: allOfPtr})
	}
	return members
}

func (n *schemaNormalizer) takeObjectListToTarget(
	node map[string]any,
	path, ptr, key, targetListPtr string,
) ([]any, map[string]string) {
	raw, exists := node[key]
	delete(node, key)
	list, ok := raw.([]any)
	if !ok {
		if exists {
			n.record(joinPath(path, key), SchemaChangeMalformed, oneKeyword(key, raw))
		}
		return nil, nil
	}
	return n.normalizedObjectsToTarget(list, joinPath(path, key), joinPointer(ptr, key), targetListPtr)
}

func (n *schemaNormalizer) normalizedObjectsToTarget(
	list []any,
	path, srcListPtr, dstListPtr string,
) ([]any, map[string]string) {
	out := make([]any, 0, len(list))
	shifts := map[string]string{}
	for i, raw := range list {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		srcElemPtr := joinPointer(srcListPtr, strconv.Itoa(i))
		dstElemPtr := joinPointer(dstListPtr, strconv.Itoa(len(out)))
		out = append(out, n.node(m, branchPath(path, i), srcElemPtr))
		if srcElemPtr != dstElemPtr {
			shifts[srcElemPtr] = dstElemPtr
		}
	}
	return out, shifts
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
func (n *schemaNormalizer) mergeAllOf(node map[string]any, path, ptr string, members []indexedSchemaMember) {
	for _, m := range members {
		n.mergeSchemaInto(node, path, ptr, m.schema, m.ptr)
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
func (n *schemaNormalizer) mergeSchemaInto(dst map[string]any, path, ptr string, member map[string]any, memberPtr string) {
	shifts := map[string]string{}
	for key, value := range member {
		switch {
		case key == "properties":
			n.mergeProperties(dst, path, ptr, memberPtr, value, shifts)
		case key == "required":
			dst["required"] = unionRequired(dst["required"], value)
		case key == "enum":
			if existing, ok := dst["enum"]; ok {
				dst["enum"] = intersectEnums(existing, value)
				continue
			}
			dst[key] = value
		case lowerBoundKeyword[key]:
			n.discardInvalidParentKeyword(dst, path, key)
			dst[key] = pickStricterNumber(dst[key], value, true)
		case upperBoundKeyword[key]:
			n.discardInvalidParentKeyword(dst, path, key)
			dst[key] = pickStricterNumber(dst[key], value, false)
		case annotationKeyword[key]:
			n.discardInvalidParentKeyword(dst, path, key)
			// Two annotations never conflict: the node's own text wins, and
			// a member's fills in when the node has none.
			if _, exists := dst[key]; !exists {
				dst[key] = value
			}
		default:
			n.discardInvalidParentKeyword(dst, path, key)
			existing, exists := dst[key]
			if !exists {
				dst[key] = value
				if !literalDataKeyword[key] {
					shifts[joinPointer(memberPtr, key)] = joinPointer(ptr, key)
				}
				continue
			}
			if !jsonValuesEqual(existing, value) {
				n.record(path, SchemaChangeAllOfConflict, oneKeyword(key, existing))
			}
		}
	}
	n.recordShiftBatch(shifts)
}

func (n *schemaNormalizer) discardInvalidParentKeyword(dst map[string]any, path, key string) {
	existing, exists := dst[key]
	if !exists || isValidParentKeyword(key, existing) {
		return
	}
	delete(dst, key)
	n.record(joinPath(path, key), SchemaChangeMalformed, oneKeyword(key, existing))
}

func isValidParentKeyword(key string, value any) bool {
	if key == "type" {
		if isStringValue(value) {
			return true
		}
		list, ok := value.([]any)
		if !ok {
			return false
		}
		for _, item := range list {
			if isStringValue(item) {
				return true
			}
		}
		return false
	}
	if valid, ok := keywordValueShape[key]; ok {
		return valid(value)
	}
	if key == "minItems" || key == "maxItems" || key == "minProperties" || key == "maxProperties" {
		return isCountValue(value)
	}
	return true
}

// pickStricterNumber keeps the exact operand selected by keepHigher (true for
// lower bounds, false for upper bounds), comparing via canonical decimal tokens
// so json.Number values above 2^53 are never rounded through float64.
func pickStricterNumber(existing, incoming any, keepHigher bool) any {
	dx, okX := parseJSONDecimal(existing)
	if !okX {
		return incoming
	}
	dy, okY := parseJSONDecimal(incoming)
	if !okY {
		return existing
	}
	cmp := dx.cmp(dy)
	if keepHigher {
		if cmp >= 0 {
			return existing
		}
		return incoming
	}
	if cmp <= 0 {
		return existing
	}
	return incoming
}

// jsonDecimal is an exact base-10 representation of a finite JSON number: 0
// has sign == 0; non-zero values represent sign * mantissa * 10^scale where
// mantissa contains only ASCII digits without leading or trailing zeros.
type jsonDecimal struct {
	sign     int
	mantissa string
	scale    int
}

func (d jsonDecimal) isInt() bool {
	return d.sign == 0 || d.scale >= 0
}

func (d jsonDecimal) cmp(other jsonDecimal) int {
	if d.sign != other.sign {
		if d.sign < other.sign {
			return -1
		}
		return 1
	}
	if d.sign == 0 {
		return 0
	}
	magA := len(d.mantissa) + d.scale
	magB := len(other.mantissa) + other.scale
	var cmpMag int
	switch {
	case magA < magB:
		cmpMag = -1
	case magA > magB:
		cmpMag = 1
	default:
		cmpMag = strings.Compare(d.mantissa, other.mantissa)
	}
	if d.sign < 0 {
		return -cmpMag
	}
	return cmpMag
}

func parseJSONDecimal(value any) (jsonDecimal, bool) {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return jsonDecimal{}, false
		}
		return parseDecimalToken(strconv.FormatFloat(v, 'g', -1, 64))
	case json.Number:
		return parseDecimalToken(v.String())
	default:
		return jsonDecimal{}, false
	}
}

func parseDecimalToken(token string) (jsonDecimal, bool) {
	s := strings.TrimSpace(token)
	if s == "" {
		return jsonDecimal{}, false
	}
	sign := 1
	if s[0] == '-' {
		sign = -1
		s = s[1:]
	} else if s[0] == '+' {
		s = s[1:]
	}
	exp := 0
	if eIdx := strings.IndexAny(s, "eE"); eIdx >= 0 {
		parsedExp, err := strconv.Atoi(s[eIdx+1:])
		if err != nil || parsedExp < -308 || parsedExp > 308 {
			return jsonDecimal{}, false
		}
		exp = parsedExp
		s = s[:eIdx]
	}
	intPart, fracPart, ok := splitDecimalSignificand(s)
	if !ok {
		return jsonDecimal{}, false
	}
	digits := strings.TrimLeft(intPart+fracPart, "0")
	if digits == "" {
		return jsonDecimal{sign: 0}, true
	}
	trimmed := strings.TrimRight(digits, "0")
	scale := exp - len(fracPart) + (len(digits) - len(trimmed))
	return jsonDecimal{sign: sign, mantissa: trimmed, scale: scale}, true
}

func splitDecimalSignificand(s string) (intPart, fracPart string, ok bool) {
	if s == "" {
		return "", "", false
	}
	dot := strings.IndexByte(s, '.')
	if dot < 0 {
		return s, "", isASCIIDigits(s)
	}
	intPart = s[:dot]
	fracPart = s[dot+1:]
	if (intPart == "" && fracPart == "") || strings.IndexByte(fracPart, '.') >= 0 {
		return "", "", false
	}
	if intPart != "" && !isASCIIDigits(intPart) {
		return "", "", false
	}
	if fracPart != "" && !isASCIIDigits(fracPart) {
		return "", "", false
	}
	return intPart, fracPart, true
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// jsonValuesEqual compares two decoded JSON values with mathematical equality
// for numbers (so 1 and 1.0 match while 9007199254740992 and 9007199254740993
// stay distinct).
func jsonValuesEqual(a, b any) bool {
	if da, okA := parseJSONDecimal(a); okA {
		if db, okB := parseJSONDecimal(b); okB {
			return da == db
		}
		return false
	}
	if _, okB := parseJSONDecimal(b); okB {
		return false
	}
	switch va := a.(type) {
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !jsonValuesEqual(va[i], vb[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, v := range va {
			other, exists := vb[k]
			if !exists || !jsonValuesEqual(v, other) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

// mergeProperties unions the member's properties into dst's, by name. Two
// different schemas for the same name become an anyOf choice: both must hold
// and one schema cannot say that, so the choice widens while keeping both
// types visible.
func (n *schemaNormalizer) mergeProperties(
	dst map[string]any,
	path, ptr, memberPtr string,
	value any,
	shifts map[string]string,
) {
	incoming, ok := value.(map[string]any)
	if !ok {
		return
	}
	existing, _ := dst["properties"].(map[string]any)
	if existing == nil {
		existing = map[string]any{}
	}
	srcPropsPtr := joinPointer(memberPtr, "properties")
	dstPropsPtr := joinPointer(ptr, "properties")
	for name, prop := range incoming {
		srcPropPtr := joinPointer(srcPropsPtr, name)
		dstPropPtr := joinPointer(dstPropsPtr, name)
		current, exists := existing[name]
		if !exists || jsonValuesEqual(current, prop) {
			existing[name] = prop
			shifts[srcPropPtr] = dstPropPtr
			continue
		}
		dstBranchPtr := joinPointer(dstPropPtr, "anyOf")
		if n.referencedPointers[dstPropPtr] {
			shifts[dstPropPtr] = joinPointer(dstBranchPtr, "0")
		}
		shifts[srcPropPtr] = joinPointer(dstBranchPtr, "1")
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
			if jsonValuesEqual(item, other) {
				out = append(out, item)
				break
			}
		}
	}
	return out
}

// mergeOneOfIntoAnyOf folds oneOf branches into anyOf. With no sibling anyOf
// the oneOf branches become anyOf branches unchanged. With both keywords
// present, a value must satisfy one anyOf branch AND one oneOf branch, so all
// compatible branch pairs are intersected; incompatible pairs denote an empty
// intersection and are omitted, falling back to the widening union only when
// the complete intersection cannot be represented in Schema.
func (n *schemaNormalizer) mergeOneOfIntoAnyOf(node map[string]any, path, ptr string) {
	oneOf, ok := node["oneOf"].([]any)
	if !ok {
		return
	}
	original := shallowCopy(node)
	delete(node, "oneOf")
	oneOfPtr := joinPointer(ptr, "oneOf")
	anyOfPtr := joinPointer(ptr, "anyOf")
	existing, hasAnyOf := node["anyOf"].([]any)
	if !hasAnyOf || len(existing) == 0 {
		node["anyOf"] = oneOf
		n.recordShiftBatch(map[string]string{oneOfPtr: anyOfPtr})
		n.record(path, SchemaChangeOneOf, original)
		return
	}
	branchesReferenced := n.referencedPointers[oneOfPtr] || n.referencedPointers[anyOfPtr]
	if !branchesReferenced {
		if merged, ok := intersectBranchLists(oneOf, existing); ok {
			node["anyOf"] = merged
			n.record(path, SchemaChangeOneOf, original)
			return
		}
	}
	shifts := make(map[string]string, len(oneOf))
	for i := range oneOf {
		shifts[joinPointer(oneOfPtr, strconv.Itoa(i))] = joinPointer(anyOfPtr, strconv.Itoa(len(existing)+i))
	}
	n.recordShiftBatch(shifts)
	node["anyOf"] = append(existing, oneOf...)
	n.record(path, SchemaChangeOneOf, original)
}

// intersectBranchLists computes the disjunctive normal form of (left AND right)
// across two branch lists. Incompatible pairs are omitted because their
// intersection is empty; ok is false when a non-object branch is present, a
// pair's intersection cannot be expressed as a single Schema, or every pair is
// empty (since Schema cannot express an empty alternative set).
func intersectBranchLists(left, right []any) ([]any, bool) {
	merged := make([]any, 0, len(left))
	for _, lRaw := range left {
		lMap, ok := lRaw.(map[string]any)
		if !ok {
			return nil, false
		}
		for _, rRaw := range right {
			rMap, ok := rRaw.(map[string]any)
			if !ok {
				return nil, false
			}
			pair, empty, representable := intersectBranchPair(lMap, rMap)
			if !representable {
				return nil, false
			}
			if !empty {
				merged = append(merged, pair)
			}
		}
	}
	if len(merged) == 0 {
		return nil, false
	}
	return merged, true
}

func intersectTypes(a, b string) (string, bool) {
	switch {
	case a == "":
		return b, true
	case b == "":
		return a, true
	case a == b:
		return a, true
	case (a == "integer" && b == "number") || (a == "number" && b == "integer"):
		return "integer", true
	default:
		return "", false
	}
}

func intersectBranchPair(left, right map[string]any) (pair map[string]any, empty bool, representable bool) {
	leftType, _ := left["type"].(string)
	rightType, _ := right["type"].(string)
	mergedType, ok := intersectTypes(leftType, rightType)
	if !ok {
		return nil, true, true
	}
	pair = shallowCopy(left)
	if mergedType != "" {
		pair["type"] = mergedType
	}
	for key, val := range right {
		if key == "type" {
			continue
		}
		cur, exists := pair[key]
		if !exists {
			pair[key] = val
			continue
		}
		mergedVal, pairEmpty, rep := intersectSharedBranchKeyword(key, cur, val)
		if !rep {
			return nil, false, false
		}
		if pairEmpty {
			return nil, true, true
		}
		pair[key] = mergedVal
	}
	if enumRaw, hasEnum := pair["enum"]; hasEnum {
		enumList, ok := enumRaw.([]any)
		if ok {
			if mergedType != "" {
				enumList = filterEnumByType(enumList, mergedType)
			}
			if len(enumList) == 0 {
				return nil, true, true
			}
			pair["enum"] = enumList
		}
	}
	return pair, false, true
}

func intersectSharedBranchKeyword(key string, cur, val any) (merged any, empty bool, representable bool) {
	switch {
	case key == "enum":
		inter, ok := cur.([]any)
		_, okVal := val.([]any)
		if !ok || !okVal {
			return nil, false, false
		}
		res := intersectEnums(inter, val).([]any)
		return res, len(res) == 0, true
	case key == "required":
		return unionRequired(cur, val), false, true
	case lowerBoundKeyword[key]:
		return pickStricterNumber(cur, val, true), false, true
	case upperBoundKeyword[key]:
		return pickStricterNumber(cur, val, false), false, true
	case annotationKeyword[key]:
		return cur, false, true
	default:
		if cur == nil || jsonValuesEqual(cur, val) {
			return val, false, true
		}
		return nil, false, false
	}
}

func filterEnumByType(enumList []any, schemaType string) []any {
	out := make([]any, 0, len(enumList))
	for _, item := range enumList {
		t := jsonTypeOf(item)
		if t == schemaType || (schemaType == "number" && t == "integer") {
			out = append(out, item)
		}
	}
	return out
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
		if d, ok := parseJSONDecimal(v); ok {
			if d.isInt() {
				return "integer"
			}
			return "number"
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
func (n *schemaNormalizer) rewriteTypeList(node map[string]any, path, ptr string) {
	raw, ok := node["type"].([]any)
	if !ok {
		return
	}
	names := extractTypeNames(raw)
	if len(names) == 0 {
		delete(node, "type")
		n.record(path, SchemaChangeMalformed, oneKeyword("type", raw))
		return
	}
	original := shallowCopy(node)
	delete(node, "type")
	branches, claimed := buildTypeListBranches(node, names)
	n.pruneTypeListKeywords(node, ptr, claimed, len(names) > 1)
	n.assignTypeListBranches(node, ptr, names, branches)
	n.record(path, SchemaChangeTypeList, original)
}

func extractTypeNames(raw []any) []string {
	var names []string
	for _, item := range raw {
		if name, ok := item.(string); ok {
			names = append(names, name)
		}
	}
	return names
}

func buildTypeListBranches(node map[string]any, names []string) ([]any, map[string]bool) {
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
	return branches, claimed
}

func (n *schemaNormalizer) pruneTypeListKeywords(node map[string]any, ptr string, claimed map[string]bool, multiType bool) {
	for key := range claimed {
		if childSchemaKeywords[key] && n.referencedPointers[joinPointer(ptr, key)] {
			continue
		}
		delete(node, key)
	}
	if !multiType {
		return
	}
	for key := range typeSpecificKeyword {
		if claimed[key] {
			continue
		}
		if childSchemaKeywords[key] && n.referencedPointers[joinPointer(ptr, key)] {
			continue
		}
		delete(node, key)
	}
}

func (n *schemaNormalizer) assignTypeListBranches(node map[string]any, ptr string, names []string, branches []any) {
	existing, hasAnyOf := node["anyOf"].([]any)
	if !hasAnyOf || len(existing) == 0 {
		node["anyOf"] = branches
		return
	}
	anyOfPtr := joinPointer(ptr, "anyOf")
	anyOfReferenced := n.referencedPointers[anyOfPtr]
	if !anyOfReferenced {
		if merged, ok := intersectBranchLists(branches, existing); ok {
			node["anyOf"] = merged
			return
		}
	}
	if len(names) == 1 {
		node["type"] = names[0]
		return
	}
	nested := nestExistingAnyOfIntoTypeBranches(branches, existing)
	if len(nested) > 0 {
		if anyOfReferenced {
			n.recordShiftBatch(map[string]string{
				anyOfPtr: joinPointer(joinPointer(anyOfPtr, "0"), "anyOf"),
			})
		}
		node["anyOf"] = nested
		return
	}
	node["anyOf"] = append(existing, branches...)
}

func nestExistingAnyOfIntoTypeBranches(branches, existing []any) []any {
	out := make([]any, 0, len(branches))
	for _, rawBranch := range branches {
		bMap, ok := rawBranch.(map[string]any)
		if !ok {
			continue
		}
		bType, _ := bMap["type"].(string)
		if !hasCompatibleBranch(bType, existing) {
			continue
		}
		cloned := shallowCopy(bMap)
		cloned["anyOf"] = existing
		out = append(out, cloned)
	}
	return out
}

func hasCompatibleBranch(targetType string, existing []any) bool {
	for _, raw := range existing {
		eMap, ok := raw.(map[string]any)
		if !ok {
			return true
		}
		eType, _ := eMap["type"].(string)
		if _, compat := intersectTypes(targetType, eType); compat {
			return true
		}
	}
	return false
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
	d, ok := parseJSONDecimal(v)
	return ok && d.sign >= 0 && d.isInt()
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
