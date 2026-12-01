package api

import (
	"encoding/json"
	"strings"
)

// botDeliveryAnnouncesMore: a delivered message that ends with ":" ("Te las paso
// tal cual:") promises content that is not in it, so the early stop must not
// close the turn (QA prod 2026-12-01: the conditions were announced and never
// sent). The next model call sends the content or ends the turn.
func botDeliveryAnnouncesMore(content []botBlock) bool {
	for _, b := range content {
		if b.Type != "tool_use" || b.Name != "send_message" {
			continue
		}
		var in struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(b.Input, &in) != nil {
			continue
		}
		if strings.HasSuffix(strings.TrimSpace(in.Message), ":") {
			return true
		}
	}
	return false
}
