package bluebubbles

// A bounded decoder for the NSKeyedArchiver plists BlueBubbles passes through
// as payloadData (converted to JSON by bplist-parser).

import (
	"math"
	"net/url"
	"strings"
)

const (
	maxArchiveDepth      = 64
	maxArchiveResolveOps = 10000
)

// nsKeyedUnarchiver resolves the UID references of an NSKeyedArchiver plist,
// bounded in depth and work so cyclic or exponential archives can't hang it.
type nsKeyedUnarchiver struct {
	objects    []any
	visiting   map[int]bool
	resolveOps int
}

func (u *nsKeyedUnarchiver) budgetLeft() bool {
	u.resolveOps++
	return u.resolveOps <= maxArchiveResolveOps
}

// getArchiveField reads $name or name.
func getArchiveField(m map[string]any, name string) (any, bool) {
	if v, ok := m["$"+name]; ok {
		return v, true
	}
	v, ok := m[name]
	return v, ok
}

// asNonNegInt reads a non-negative integer from a JSON number.
func asNonNegInt(v any) (int, bool) {
	n, ok := v.(float64)
	if !ok || n < 0 || n != math.Trunc(n) || n > math.MaxInt32 {
		return 0, false
	}
	return int(n), true
}

// extractUID reads a {"UID": n} reference.
func extractUID(v any) (int, bool) {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return 0, false
	}
	for _, key := range []string{"UID", "CF$UID", "$uid"} {
		if raw, ok := m[key]; ok {
			return asNonNegInt(raw)
		}
	}
	return 0, false
}

// decodeNodeBuffer reads a Node.js Buffer serialized as {"type":"Buffer","data":[...]}.
func decodeNodeBuffer(m map[string]any) ([]byte, bool) {
	if t, ok := m["type"].(string); !ok || t != "Buffer" {
		return nil, false
	}
	raw, ok := m["data"].([]any)
	if !ok || len(raw) == 0 || len(raw) > maxInlineDataBytes {
		return nil, false
	}
	out := make([]byte, len(raw))
	for i, elem := range raw {
		b, ok := asNonNegInt(elem)
		if !ok || b > 255 {
			return nil, false
		}
		out[i] = byte(b)
	}
	return out, true
}

func (u *nsKeyedUnarchiver) resolveUID(uid int, depth int) any {
	if depth > maxArchiveDepth || uid >= len(u.objects) || u.visiting[uid] || !u.budgetLeft() {
		return nil
	}
	if s, ok := u.objects[uid].(string); ok && uid == 0 && (s == "$null" || s == "null") {
		return nil
	}
	u.visiting[uid] = true
	defer delete(u.visiting, uid)
	return u.resolveValue(u.objects[uid], depth+1)
}

func (u *nsKeyedUnarchiver) resolveValue(v any, depth int) any {
	if v == nil || depth > maxArchiveDepth || !u.budgetLeft() {
		return nil
	}
	if uid, ok := extractUID(v); ok && len(u.objects) > 0 {
		return u.resolveUID(uid, depth)
	}
	switch val := v.(type) {
	case string:
		if val == "$null" {
			return nil
		}
		return val
	case []any:
		return u.resolveList(val, depth)
	case map[string]any:
		return u.resolveMap(val, depth)
	}
	return v
}

func (u *nsKeyedUnarchiver) resolveList(list []any, depth int) []any {
	out := make([]any, 0, len(list))
	for _, item := range list {
		if u.resolveOps > maxArchiveResolveOps {
			break
		}
		out = append(out, u.resolveValue(item, depth+1))
	}
	return out
}

// resolveClassInfo returns the object's class name and class hierarchy.
func (u *nsKeyedUnarchiver) resolveClassInfo(m map[string]any, depth int) (string, []string) {
	rawClass, ok := getArchiveField(m, "class")
	if !ok {
		return "", nil
	}
	classMap, _ := rawClass.(map[string]any)
	if uid, isUID := extractUID(rawClass); isUID && len(u.objects) > 0 {
		if depth >= maxArchiveDepth || uid >= len(u.objects) || u.visiting[uid] || !u.budgetLeft() {
			return "", nil
		}
		classMap, _ = u.objects[uid].(map[string]any)
	}
	var className string
	if rawName, ok := getArchiveField(classMap, "classname"); ok {
		className, _ = rawName.(string)
	}
	var classes []string
	if rawClasses, ok := getArchiveField(classMap, "classes"); ok {
		list, _ := rawClasses.([]any)
		for _, item := range list {
			if s, ok := item.(string); ok && s != "" {
				classes = append(classes, s)
			}
		}
	}
	return className, classes
}

// resolveFoundation decodes the Foundation classes a link preview uses
// (NSURL, NSDictionary, NSArray, NSString, NSData, NSValue).
func (u *nsKeyedUnarchiver) resolveFoundation(m map[string]any, className string, depth int) (any, bool) {
	if _, hasRel := m["NS.relative"]; hasRel || className == "NSURL" {
		rel, _ := u.resolveValue(m["NS.relative"], depth+1).(string)
		base, _ := u.resolveValue(m["NS.base"], depth+1).(string)
		if resolved := resolveNSURL(base, rel); resolved != "" {
			return resolved, true
		}
		return nil, true
	}
	if rawBase, hasBase := m["NS.base"]; hasBase {
		if base, _ := u.resolveValue(rawBase, depth+1).(string); base != "" {
			return base, true
		}
		return nil, true
	}
	keys, keysOK := m["NS.keys"].([]any)
	objs, objsOK := m["NS.objects"].([]any)
	switch {
	case keysOK && objsOK:
		out := make(map[string]any, min(len(keys), len(objs)))
		for i := 0; i < len(keys) && i < len(objs) && u.resolveOps <= maxArchiveResolveOps; i++ {
			if k, ok := u.resolveValue(keys[i], depth+1).(string); ok && k != "" {
				out[k] = u.resolveValue(objs[i], depth+1)
			}
		}
		return out, true
	case objsOK:
		return u.resolveList(objs, depth), true
	}
	if s, ok := u.resolveValue(m["NS.string"], depth+1).(string); ok {
		return s, true
	}
	if b, ok := u.resolveValue(m["NS.data"], depth+1).([]byte); ok {
		return b, true
	}
	if rawSize, hasSize := m["NS.sizeval"]; hasSize {
		return u.resolveValue(rawSize, depth+1), true
	}
	return nil, false
}

func (u *nsKeyedUnarchiver) resolveMap(m map[string]any, depth int) any {
	if buf, ok := decodeNodeBuffer(m); ok {
		return buf
	}
	className, classHierarchy := u.resolveClassInfo(m, depth)
	if v, ok := u.resolveFoundation(m, className, depth); ok {
		return v
	}
	out := make(map[string]any, len(m)+2)
	for k, v := range m {
		if k == "$class" || k == "class" {
			continue
		}
		if u.resolveOps > maxArchiveResolveOps {
			break
		}
		out[k] = u.resolveValue(v, depth+1)
	}
	if className != "" {
		out["$classname"] = className
	}
	if len(classHierarchy) > 0 {
		out["$classes"] = classHierarchy
	}
	return out
}

func resolveNSURL(base, rel string) string {
	base, rel = strings.TrimSpace(base), strings.TrimSpace(rel)
	if base == "" || rel == "" {
		return base + rel
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return rel
	}
	relURL, err := url.Parse(rel)
	if err != nil {
		return rel
	}
	return baseURL.ResolveReference(relURL).String()
}

// unarchivePayloadData resolves payloadData into its root object.
func unarchivePayloadData(payloadData any) map[string]any {
	root := payloadData
	// BlueBubbles's bplist-parser wraps the root plist object in a single-element array.
	if arr, ok := root.([]any); ok {
		if len(arr) == 0 {
			return nil
		}
		root = arr[0]
	}
	rootMap, ok := root.(map[string]any)
	if !ok || len(rootMap) == 0 {
		return nil
	}
	u := &nsKeyedUnarchiver{visiting: make(map[int]bool)}

	rawObjects, hasObjects := getArchiveField(rootMap, "objects")
	rawTop, hasTop := getArchiveField(rootMap, "top")
	if !hasObjects || !hasTop {
		// Already unarchived: still normalize through the bounded resolver.
		m, _ := u.resolveValue(rootMap, 0).(map[string]any)
		return m
	}
	objects, _ := rawObjects.([]any)
	topMap, _ := rawTop.(map[string]any)
	if len(objects) == 0 || len(topMap) == 0 {
		return nil
	}
	var rootRef any
	for _, key := range []string{"root", "$0", "richLinkMetadata"} {
		if v, ok := topMap[key]; ok {
			rootRef = v
			break
		}
	}
	if rootRef == nil && len(topMap) == 1 {
		for _, v := range topMap {
			rootRef = v
		}
	}
	if rootRef == nil {
		return nil
	}
	u.objects = objects
	var resolved any
	if uid, ok := extractUID(rootRef); ok {
		resolved = u.resolveUID(uid, 0)
	} else if uid, ok := asNonNegInt(rootRef); ok {
		resolved = u.resolveUID(uid, 0)
	} else {
		resolved = u.resolveValue(rootRef, 0)
	}
	m, _ := resolved.(map[string]any)
	return m
}
