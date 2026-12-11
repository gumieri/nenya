// Package pipeline — media-budget support (work item 4b16e663): stable
// oldest-first cuts of inline media parts so a provider media-count /
// payload-too-large rejection can self-heal without full compaction.
package pipeline

// MediaBudgetOmittedMarker is the visible text part that replaces a
// message content array emptied by a media-budget cut (the vision-gate
// marker family — never a bare empty array).
const MediaBudgetOmittedMarker = "[image omitted: provider media budget]"

// isMediaPart reports whether a content part carries inline media: OpenAI's
// `image_url` or Anthropic's `image` block (the same shapes
// gateway.imageTokensInMessage prices).
func isMediaPart(part map[string]interface{}) bool {
	typ, _ := part["type"].(string)
	return typ == "image_url" || typ == "image"
}

// CountInlineMedia counts the inline media parts across a payload's
// messages, in both wire shapes.
func CountInlineMedia(payload map[string]interface{}) int {
	count := 0
	forEachMessageContent(payload, func(_ map[string]interface{}, content []interface{}) {
		for _, partRaw := range content {
			if part, ok := partRaw.(map[string]interface{}); ok && isMediaPart(part) {
				count++
			}
		}
	})
	return count
}

// DropOldestInlineMedia removes up to maxDrops inline media parts from the
// payload's messages, OLDEST first — stable cuts: message and part
// positions decide, so identical payloads cut identically across retries.
// A content array emptied by the cut becomes a single visible marker text
// part, never a bare empty array. Returns the number of parts dropped.
func DropOldestInlineMedia(payload map[string]interface{}, maxDrops int) int {
	if maxDrops <= 0 {
		return 0
	}
	dropped := 0
	forEachMessageContent(payload, func(msg map[string]interface{}, content []interface{}) {
		if dropped >= maxDrops {
			return
		}
		mediaIndexes := make([]int, 0, len(content))
		for idx, partRaw := range content {
			if part, ok := partRaw.(map[string]interface{}); ok && isMediaPart(part) {
				mediaIndexes = append(mediaIndexes, idx)
			}
		}
		if len(mediaIndexes) == 0 {
			return
		}
		cut := len(mediaIndexes)
		if remaining := maxDrops - dropped; cut > remaining {
			cut = remaining
		}
		dropSet := make(map[int]bool, cut)
		for _, idx := range mediaIndexes[:cut] {
			dropSet[idx] = true
		}
		rebuilt := make([]interface{}, 0, len(content)-cut)
		for idx, partRaw := range content {
			if dropSet[idx] {
				continue
			}
			rebuilt = append(rebuilt, partRaw)
		}
		if len(rebuilt) == 0 {
			rebuilt = append(rebuilt, map[string]interface{}{
				"type": "text",
				"text": MediaBudgetOmittedMarker,
			})
		}
		msg["content"] = rebuilt
		dropped += cut
	})
	return dropped
}

// forEachMessageContent visits every message's content array of a payload
// in order, oldest message first, handing the live message map (so a
// visitor may rewrite msg["content"]) and the array. Distinct from
// content.go's text-only walkMessageContent: this visitor sees every
// content ARRAY (media parts included) and may mutate it. Nil-safe:
// payloads without messages (or with non-array content) are skipped.
func forEachMessageContent(payload map[string]interface{}, visit func(msg map[string]interface{}, content []interface{})) {
	msgs, ok := payload["messages"].([]interface{})
	if !ok {
		return
	}
	for _, msgRaw := range msgs {
		msg, ok := msgRaw.(map[string]interface{})
		if !ok {
			continue
		}
		content, ok := msg["content"].([]interface{})
		if !ok {
			continue
		}
		visit(msg, content)
	}
}
