package pipeline

import (
	"strings"
	"testing"
)

// Gateway Hardening II (work item 4b16e663): stable oldest-first cuts of
// inline media for the media-budget recovery ladder.

func mediaPayload(partsPerMessage ...int) map[string]interface{} {
	msgs := make([]interface{}, 0, len(partsPerMessage))
	for mi, n := range partsPerMessage {
		content := make([]interface{}, 0, n+1)
		content = append(content, map[string]interface{}{"type": "text", "text": "msg"})
		for pi := 0; pi < n; pi++ {
			content = append(content, map[string]interface{}{
				"type":      "image_url",
				"image_url": map[string]interface{}{"url": "data:image/png;base64,AAAA"},
				"_id":       mi*100 + pi,
			})
		}
		msgs = append(msgs, map[string]interface{}{"role": "user", "content": content})
	}
	return map[string]interface{}{"messages": msgs}
}

func partIDs(content []interface{}) []int {
	ids := make([]int, 0, len(content))
	for _, partRaw := range content {
		part, ok := partRaw.(map[string]interface{})
		if !ok {
			continue
		}
		if id, ok := part["_id"].(int); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

// TestDropOldestInlineMediaOldestFirst pins the cut order: drops remove the
// oldest media (message position, then part position) first — the newest
// media and all text survive.
func TestDropOldestInlineMediaOldestFirst(t *testing.T) {
	payload := mediaPayload(2, 2) // msg0: text+m0+m1, msg1: text+m100+m101
	dropped := DropOldestInlineMedia(payload, 2)
	if dropped != 2 {
		t.Fatalf("dropped %d, want 2", dropped)
	}
	msgs := payload["messages"].([]interface{})
	first := msgs[0].(map[string]interface{})["content"].([]interface{})
	second := msgs[1].(map[string]interface{})["content"].([]interface{})

	firstIDs := partIDs(first)
	if len(firstIDs) != 0 {
		t.Fatalf("msg0 must have lost both media: %v", firstIDs)
	}
	secondIDs := partIDs(second)
	if len(secondIDs) != 2 || secondIDs[0] != 100 || secondIDs[1] != 101 {
		t.Fatalf("msg1 media must survive intact: %v", secondIDs)
	}
}

// TestDropOldestInlineMediaMarkerOnEmpty pins the marker: a content array
// emptied by the cut becomes a single visible marker text part — never a
// bare empty array. The fixture carries ONLY media so the cut truly
// empties the array.
func TestDropOldestInlineMediaMarkerOnEmpty(t *testing.T) {
	payload := map[string]interface{}{"messages": []interface{}{
		map[string]interface{}{"role": "user", "content": []interface{}{
			map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": "data:image/png;base64,AAAA"}},
		}},
	}}
	if dropped := DropOldestInlineMedia(payload, 1); dropped != 1 {
		t.Fatalf("dropped %d, want 1", dropped)
	}
	content := payload["messages"].([]interface{})[0].(map[string]interface{})["content"].([]interface{})
	if len(content) != 1 {
		t.Fatalf("the emptied array must hold exactly the marker: %d parts", len(content))
	}
	text, _ := content[0].(map[string]interface{})["text"].(string)
	if !strings.Contains(text, MediaBudgetOmittedMarker) {
		t.Fatalf("the marker must be visible: %q", text)
	}
}

// TestDropOldestInlineMediaLadder pins the ladder convergence: each step
// halves the remaining media (minimum one), so repeated steps exhaust the
// media deterministically and then no-op.
func TestDropOldestInlineMediaLadder(t *testing.T) {
	payload := mediaPayload(4) // one message, four images
	total := 0
	for step := 0; step < 6; step++ {
		dropped := DropOldestInlineMedia(payload, 1) // the ladder's min-one per step
		total += dropped
		if dropped == 0 {
			break
		}
	}
	if total != 4 {
		t.Fatalf("the ladder dropped %d media across steps, want 4", total)
	}
	if CountInlineMedia(payload) != 0 {
		t.Fatalf("the payload must carry no media after exhaustion")
	}
}

// TestCountInlineMedia pins the counter across both wire shapes.
func TestCountInlineMedia(t *testing.T) {
	payload := map[string]interface{}{"messages": []interface{}{
		map[string]interface{}{"role": "user", "content": []interface{}{
			map[string]interface{}{"type": "text", "text": "x"},
			map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": "data:image/png;base64,AAAA"}},
		}},
		map[string]interface{}{"role": "user", "content": []interface{}{
			map[string]interface{}{"type": "image", "source": map[string]interface{}{"type": "base64", "media_type": "image/png", "data": "AAAA"}},
		}},
		map[string]interface{}{"role": "user", "content": "plain string carries no media"},
	}}
	if got := CountInlineMedia(payload); got != 2 {
		t.Fatalf("CountInlineMedia = %d, want 2 (one OpenAI image_url + one Anthropic image)", got)
	}
}
