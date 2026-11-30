package api

import (
	"encoding/json"
	"testing"
)

func TestBotDeliveryAnnouncesMore(t *testing.T) {
	mk := func(msg string) []botBlock {
		in, _ := json.Marshal(map[string]string{"message": msg})
		return []botBlock{{Type: "tool_use", Name: "send_message", Input: in}}
	}
	if !botDeliveryAnnouncesMore(mk("Te las paso tal cual para que la copies:")) {
		t.Fatal("want announce")
	}
	if botDeliveryAnnouncesMore(mk("Hecho, guardado.")) {
		t.Fatal("want no announce")
	}
}
