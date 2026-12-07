package bluebubbles

// Rich link previews. BlueBubbles exposes a link's metadata only as the raw
// NSKeyedArchiver plist of the message's payloadData (converted to JSON by
// bplist-parser), plus hidden .pluginPayloadAttachment files holding the
// preview images. This file unarchives just enough of that to fill
// imessage.RichLink.

import (
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/gabriel-vasile/mimetype"

	"go.mau.fi/mautrix-imessage/imessage"
)

const (
	urlBalloonBundleID   = "com.apple.messages.URLBalloonProvider"
	maxArchiveDepth      = 64
	maxArchiveResolveOps = 10000
	maxInlineDataBytes   = 20 * 1024 * 1024
)

var errPreviewAttachmentTooLarge = errors.New("rich link preview attachment exceeds maximum allowed size")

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

func matchObjectClass(m map[string]any, match func(string) bool) bool {
	if rawName, ok := getArchiveField(m, "classname"); ok {
		if name, ok := rawName.(string); ok && match(name) {
			return true
		}
	}
	rawClasses, _ := getArchiveField(m, "classes")
	switch list := rawClasses.(type) {
	case []string:
		for _, c := range list {
			if match(c) {
				return true
			}
		}
	case []any:
		for _, item := range list {
			if c, ok := item.(string); ok && match(c) {
				return true
			}
		}
	}
	return false
}

// isAppExtensionObject reports iMessage app, Digital Touch, payment and
// handwriting payloads, which aren't link previews.
func isAppExtensionObject(m map[string]any) bool {
	return matchObjectClass(m, func(name string) bool {
		for _, prefix := range []string{"MSMessage", "CKBrowser", "PKPeerPayment", "ETMessage", "HWHandwriting", "IMBalloonApp"} {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		}
		return false
	})
}

func isRichLinkClassObject(m map[string]any) bool {
	return matchObjectClass(m, func(name string) bool {
		return name == "RichLink" || name == "LPLinkMetadata"
	})
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
	}
	return ""
}

// parseCGSize reads a CGSize as "{w, h}" or {"width": w, "height": h}.
func parseCGSize(v any) *imessage.RichLinkAssetSize {
	var w, h float64
	switch val := v.(type) {
	case string:
		s := strings.TrimSpace(val)
		if !strings.HasPrefix(s, "{") || !strings.HasSuffix(s, "}") {
			return nil
		}
		parts := strings.Split(s[1:len(s)-1], ",")
		if len(parts) != 2 {
			return nil
		}
		var errW, errH error
		w, errW = strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
		h, errH = strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		if errW != nil || errH != nil {
			return nil
		}
	case map[string]any:
		if nested, ok := val["NS.sizeval"]; ok {
			return parseCGSize(nested)
		}
		var okW, okH bool
		if w, okW = val["width"].(float64); !okW {
			w, okW = val["Width"].(float64)
		}
		if h, okH = val["height"].(float64); !okH {
			h, okH = val["Height"].(float64)
		}
		if !okW || !okH {
			return nil
		}
	default:
		return nil
	}
	if !(w > 0 && h > 0) || math.IsInf(w, 0) || math.IsInf(h, 0) {
		return nil
	}
	return &imessage.RichLinkAssetSize{Width: w, Height: h}
}

func stripMimeParams(mime string) string {
	if idx := strings.IndexByte(mime, ';'); idx >= 0 {
		mime = mime[:idx]
	}
	return strings.ToLower(strings.TrimSpace(mime))
}

func normalizeImageMimeType(mime string) string {
	if clean := stripMimeParams(mime); strings.HasPrefix(clean, "image/") {
		return clean
	}
	return ""
}

// parseRichLinkAsset reads an image's metadata and the index of the
// attachment holding its bytes (-1 if none).
func parseRichLinkAsset(raw any) (*imessage.RichLinkAsset, int) {
	m, _ := raw.(map[string]any)
	if len(m) == 0 {
		return nil, -1
	}
	subIdx := -1
	rawIdx, ok := m["richLinkImageAttachmentSubstituteIndex"]
	if !ok {
		rawIdx = m["richLinkAttachmentSubstituteIndex"]
	}
	if idx, ok := asNonNegInt(rawIdx); ok {
		subIdx = idx
	}

	asset := &imessage.RichLinkAsset{}
	if mt := firstNonEmptyString(m, "MIMEType", "mimeType"); mt != "" {
		asset.MimeType = stripMimeParams(mt)
	} else if t := firstNonEmptyString(m, "type"); strings.Contains(t, "/") {
		asset.MimeType = stripMimeParams(t)
	}
	if props, ok := m["properties"].(map[string]any); ok {
		asset.Size = parseCGSize(props["size"])
	}
	if asset.Size == nil {
		asset.Size = parseCGSize(m["size"])
	}
	if inlineData, ok := m["data"].([]byte); ok && len(inlineData) > 0 {
		asset.Source = &imessage.RichLinkAssetSource{Data: inlineData}
	}
	if asset.MimeType == "" && asset.Size == nil && asset.Source == nil {
		return nil, subIdx
	}
	return asset, subIdx
}

func mergeRichLinkAsset(dst **imessage.RichLinkAsset, src *imessage.RichLinkAsset) {
	if src == nil {
		return
	}
	if *dst == nil {
		copied := *src
		*dst = &copied
		return
	}
	d := *dst
	if d.MimeType == "" {
		d.MimeType = src.MimeType
	}
	if d.Size == nil {
		d.Size = src.Size
	}
	if !hasAssetData(d) {
		d.Source = src.Source
	}
}

func hasAssetData(asset *imessage.RichLinkAsset) bool {
	return asset != nil && asset.Source != nil && len(asset.Source.Data) > 0
}

// parsedRichLink is a link preview plus the attachment indices of its images.
type parsedRichLink struct {
	richLink    *imessage.RichLink
	imageSubIdx int
	// iconSubIdx is the site icon's attachment, which isn't bridged.
	iconSubIdx        int
	extraImageSubIdxs []int
}

// unwrapLinkMetadata finds the LPLinkMetadata inside container objects (e.g.
// NSDictionary["richLinkMetadata"] -> RichLink -> LPLinkMetadata).
func unwrapLinkMetadata(root map[string]any) (meta map[string]any, sawRichLinkWrapper bool, ok bool) {
	meta = root
	sawRichLinkWrapper = isRichLinkClassObject(root)
	for range 4 {
		if next, isMap := meta["richLinkMetadata"].(map[string]any); isMap {
			if isAppExtensionObject(next) {
				return nil, false, false
			}
			meta, sawRichLinkWrapper = next, true
			continue
		}
		if next, isMap := meta["metadata"].(map[string]any); isMap && isRichLinkClassObject(next) {
			meta, sawRichLinkWrapper = next, true
			continue
		}
		break
	}
	return meta, sawRichLinkWrapper, !isAppExtensionObject(meta)
}

func parseRichLinkPayload(bbMessage Message) *parsedRichLink {
	bundleID, _ := bbMessage.BalloonBundleID.(string)
	bundleID = strings.TrimSpace(bundleID)
	if bundleID != "" && bundleID != urlBalloonBundleID {
		// Skip iMessage app extension / Digital Touch / sticker / payment balloons.
		return nil
	}
	root := unarchivePayloadData(bbMessage.PayloadData)
	if root == nil || isAppExtensionObject(root) {
		return nil
	}
	meta, sawRichLinkWrapper, ok := unwrapLinkMetadata(root)
	if !ok {
		return nil
	}

	rl := &imessage.RichLink{
		OriginalURL:  firstNonEmptyString(meta, "originalURL", "originalUrl"),
		URL:          firstNonEmptyString(meta, "URL", "url"),
		Title:        firstNonEmptyString(meta, "title"),
		Summary:      firstNonEmptyString(meta, "summary"),
		SelectedText: firstNonEmptyString(meta, "selectedText"),
		ItemType:     firstNonEmptyString(meta, "itemType"),
	}
	// A site name alone still makes a preview (whose attachments get consumed).
	hasSiteName := firstNonEmptyString(meta, "siteName") != ""
	parsed := &parsedRichLink{richLink: rl, imageSubIdx: -1, iconSubIdx: -1}

	parsed.collectImages(meta)
	if spec, ok := meta["specialization"].(map[string]any); ok && !isAppExtensionObject(spec) {
		hasSiteName = parsed.applySpecialization(spec) || hasSiteName
	}

	if rl.URL == "" {
		rl.URL = rl.OriginalURL
	} else if rl.OriginalURL == "" {
		rl.OriginalURL = rl.URL
	}
	if rl.URL == "" && rl.Title == "" && rl.Summary == "" && rl.SelectedText == "" && !hasSiteName {
		return nil
	}
	// Without a URL balloon or RichLink/LPLinkMetadata class, require an HTTP(S) URL
	// so unrelated non-URL payloadData blobs are not misclassified as rich links.
	if bundleID == "" && !sawRichLinkWrapper && !isValidHTTPURL(rl.URL) && !isValidHTTPURL(rl.OriginalURL) {
		return nil
	}
	return parsed
}

// collectImages reads the link image's metadata and the attachment indices of
// the image, the icon and any alternate images.
func (p *parsedRichLink) collectImages(meta map[string]any) {
	for _, key := range []string{"image", "imageMetadata"} {
		asset, idx := parseRichLinkAsset(meta[key])
		mergeRichLinkAsset(&p.richLink.Image, asset)
		if p.imageSubIdx < 0 {
			p.imageSubIdx = idx
		}
	}
	for _, key := range []string{"icon", "iconMetadata"} {
		if _, idx := parseRichLinkAsset(meta[key]); p.iconSubIdx < 0 {
			p.iconSubIdx = idx
		}
	}
	for _, listKey := range []string{"images", "alternateImages"} {
		list, _ := meta[listKey].([]any)
		for _, item := range list {
			if _, idx := parseRichLinkAsset(item); idx >= 0 {
				p.extraImageSubIdxs = append(p.extraImageSubIdxs, idx)
			}
		}
	}
}

// applySpecialization fills gaps from Apple Music, Maps, Podcasts, App Store
// and similar specialization metadata. It reports whether a site name was found.
func (p *parsedRichLink) applySpecialization(spec map[string]any) bool {
	rl := p.richLink
	if rl.Title == "" {
		rl.Title = firstNonEmptyString(spec, "title", "name", "song", "album")
	}
	if rl.Summary == "" {
		rl.Summary = firstNonEmptyString(spec, "summary", "subtitle", "caption", "artist", "address", "category")
	}
	if rl.URL == "" {
		rl.URL = firstNonEmptyString(spec, "URL", "url")
	}
	if rl.OriginalURL == "" {
		rl.OriginalURL = firstNonEmptyString(spec, "originalURL", "originalUrl")
	}
	for _, key := range []string{"artwork", "image", "thumbnail", "darkImage", "artworkMetadata", "imageMetadata", "icon", "iconMetadata"} {
		raw, exists := spec[key]
		if !exists {
			continue
		}
		asset, idx := parseRichLinkAsset(raw)
		slot := &p.iconSubIdx
		if !strings.HasPrefix(key, "icon") {
			mergeRichLinkAsset(&rl.Image, asset)
			slot = &p.imageSubIdx
		}
		if *slot < 0 {
			*slot = idx
		} else if idx >= 0 && idx != *slot {
			p.extraImageSubIdxs = append(p.extraImageSubIdxs, idx)
		}
	}
	return firstNonEmptyString(spec, "siteName", "store", "publisher") != ""
}

func isRichLinkPreviewAttachment(bbAtt Attachment, downloaded *imessage.Attachment) bool {
	return bbAtt.HideAttachment ||
		strings.HasSuffix(strings.ToLower(bbAtt.TransferName), ".pluginpayloadattachment") ||
		strings.Contains(strings.ToLower(bbAtt.UTI), "pluginpayloadattachment") ||
		(downloaded != nil && strings.HasSuffix(strings.ToLower(downloaded.FileName), ".pluginpayloadattachment"))
}

func detectPreviewImageMimeType(declaredMime string, data []byte) string {
	if m := normalizeImageMimeType(declaredMime); m != "" {
		return m
	}
	if len(data) == 0 {
		return ""
	}
	if detected := http.DetectContentType(data); strings.HasPrefix(detected, "image/") {
		return stripMimeParams(detected)
	}
	if m := mimetype.Detect(data); strings.HasPrefix(m.String(), "image/") {
		return stripMimeParams(m.String())
	}
	return ""
}

func readFileCapped(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // G304: path is the connector's own temp file, size-capped below
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // closing a read-only file can't lose data
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errPreviewAttachmentTooLarge
	}
	return data, nil
}

// readAndDeletePreviewAttachment reads a downloaded preview image and deletes
// its temp file. It returns no data unless the file is a readable image.
func (bb *blueBubbles) readAndDeletePreviewAttachment(bbAtt Attachment, att *imessage.Attachment) ([]byte, string) {
	defer bb.deletePreviewAttachment(att)
	if att == nil || att.DownloadError != "" || att.PathOnDisk == "" {
		return nil, ""
	}
	if bbAtt.TotalBytes > maxInlineDataBytes {
		bb.log.Warn().Int64("totalBytes", bbAtt.TotalBytes).Str("attachmentGUID", att.GUID).Msg("Skipping oversized rich link preview attachment")
		return nil, ""
	}
	data, err := readFileCapped(att.PathOnDisk, maxInlineDataBytes)
	if err != nil {
		bb.log.Warn().Err(err).Str("attachmentGUID", att.GUID).Msg("Failed to read rich link preview attachment")
		return nil, ""
	}
	declaredMime := att.MimeType
	if declaredMime == "" {
		declaredMime = bbAtt.MimeType
	}
	mimeType := detectPreviewImageMimeType(declaredMime, data)
	if mimeType == "" {
		return nil, ""
	}
	return data, mimeType
}

func (bb *blueBubbles) deletePreviewAttachment(att *imessage.Attachment) {
	if att == nil || !att.IsTemp || att.PathOnDisk == "" {
		return
	}
	if err := att.Delete(); err != nil && !errors.Is(err, os.ErrNotExist) {
		bb.log.Warn().Err(err).Str("attachmentGUID", att.GUID).Msg("Failed to delete consumed rich link preview temp file")
	}
}

// applyRichLinkAttachments sets message.RichLink and moves its preview images
// out of message.Attachments, so Matrix doesn't get raw .pluginPayloadAttachment
// files (and CaptionInMessage doesn't merge the link text onto a preview image).
// The remaining attachments are compacted, so a plain rich-link message has its
// text at part 0.
func (bb *blueBubbles) applyRichLinkAttachments(bbMessage Message, parsed *parsedRichLink, message *imessage.Message) {
	message.RichLink = parsed.richLink
	n := min(len(message.Attachments), len(bbMessage.Attachments))
	if n == 0 {
		return
	}
	consumed := make(map[int]bool)
	isPreview := func(idx int) bool {
		return idx >= 0 && idx < n && !consumed[idx] && isRichLinkPreviewAttachment(bbMessage.Attachments[idx], message.Attachments[idx])
	}
	// useImage consumes preview attachment idx, taking it as the link image
	// when overwrite is set or no image data is known yet. A payload index
	// never consumes an attachment that isn't a preview.
	useImage := func(idx int, overwrite bool) {
		if !isPreview(idx) {
			return
		}
		consumed[idx] = true
		if !overwrite && hasAssetData(parsed.richLink.Image) {
			bb.deletePreviewAttachment(message.Attachments[idx])
			return
		}
		bbAtt := bbMessage.Attachments[idx]
		data, mimeType := bb.readAndDeletePreviewAttachment(bbAtt, message.Attachments[idx])
		if len(data) == 0 {
			return
		}
		image := parsed.richLink.Image
		if image == nil {
			image = &imessage.RichLinkAsset{}
			parsed.richLink.Image = image
		}
		image.Source = &imessage.RichLinkAssetSource{Data: data}
		if normalizeImageMimeType(image.MimeType) == "" {
			image.MimeType = mimeType
		}
		if image.Size == nil && bbAtt.Width > 0 && bbAtt.Height > 0 {
			image.Size = &imessage.RichLinkAssetSize{Width: float64(bbAtt.Width), Height: float64(bbAtt.Height)}
		}
	}

	useImage(parsed.imageSubIdx, true)
	// The site icon isn't bridged, but its attachment is still a preview file.
	if isPreview(parsed.iconSubIdx) {
		consumed[parsed.iconSubIdx] = true
		bb.deletePreviewAttachment(message.Attachments[parsed.iconSubIdx])
	}
	for _, idx := range parsed.extraImageSubIdxs {
		useImage(idx, false)
	}
	for i := range n {
		useImage(i, false)
	}

	remaining := message.Attachments[:0]
	for i, att := range message.Attachments {
		if !consumed[i] {
			remaining = append(remaining, att)
		}
	}
	message.Attachments = remaining
	if len(remaining) == 0 {
		message.Attachments = nil
	}
}
