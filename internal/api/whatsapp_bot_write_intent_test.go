package api

import "testing"

func TestBotTextHasWriteIntent(t *testing.T) {
	yes := []string{"kmbia el precio a 45", "pon q no vale en navidá", "y q si valga el 31", "canjea la VC-1", "borra la qa bot", "sí, hazlo", "dale", "activa la d grupo", "reenvia el email"}
	no := []string{"pasa las condiciones d la d grupo", "cuantas vendims", "q tarjetas d regalo ai", "la vc-xxxx sta usada?", "q menus tiene"}
	for _, s := range yes {
		if !botTextHasWriteIntent(s) {
			t.Errorf("want write intent: %q", s)
		}
	}
	for _, s := range no {
		if botTextHasWriteIntent(s) {
			t.Errorf("want NO write intent: %q", s)
		}
	}
}
