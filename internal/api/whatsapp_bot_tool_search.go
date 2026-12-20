package api

import (
	"context"
	"encoding/json"
	"strings"
)

// wa_bot_tool_search_v1: per-turn discovery over the already scoped catalog.
// Append schemas once; preserve the prefix and keep wrap-up calls tool-free.
func botSearchCatalog(ctx context.Context, catalog []botToolDef, call botModelCaller, exec botToolExecutor) ([]botToolDef, botModelCaller, botToolExecutor) {
	active := make([]botToolDef, 0, len(catalog)+1)
	loaded := make(map[string]bool)
	for _, d := range catalog {
		switch d.Name {
		case "tool_chain", "get_date_overview", "get_day_schedule", "check_availability_for_party",
			"get_special_date_menu", "staff_bookings_overview", "special_booking_get", "get_bookings",
			"create_booking", "booking_propose_create", "special_booking_propose_create", "booking_propose_edit",
			"booking_propose_cancel", "booking_propose_reschedule", "get_menu_details", "list_menus":
		default:
			if !botDeliveryTools[d.Name] {
				continue
			}
		}
		active = append(active, d)
		loaded[d.Name] = true
	}
	if len(catalog)-len(active) < 5 {
		return catalog, call, exec
	}
	active = append(active, botToolDef{
		Name:        "tool_search",
		Description: "Carga hasta 5 herramientas para este turno sin ejecutarlas. Busca por tema breve (facturas, vinos, personal) o nombres exactos separados por espacios. Usa las herramientas cargadas en la siguiente respuesta, también en tool_chain.",
		InputSchema: botSchema(`{"type":"object","properties":{"query":{"type":"string","minLength":1,"maxLength":160}},"required":["query"],"additionalProperties":false}`),
	})
	botCheckpointCtx(ctx, "wa_bot_tool_search_v1", "catalog=%d initial=%d", len(catalog), len(active))
	caller := func(ctx context.Context, system string, messages []botMessage, tools []botToolDef) (botLLMResponse, string, error) {
		if len(tools) > 0 {
			tools = active
			system += "\nSi falta una herramienta mencionada en las instrucciones, usa tool_search por nombre antes de recurrir al panel."
		}
		return call(ctx, system, messages, tools)
	}
	search := func(ctx context.Context, name string, input json.RawMessage) (string, error) {
		if name != "tool_search" {
			return exec(ctx, name, input)
		}
		var in struct {
			Query string `json:"query"`
		}
		if json.Unmarshal(input, &in) != nil || len(in.Query) > 640 || strings.TrimSpace(in.Query) == "" {
			return `{"error":"Indica un tema o nombre breve en query"}`, nil
		}
		terms := strings.Fields(strings.ReplaceAll(botFoldText(in.Query), ",", " "))
		before := len(active)
		matches := []string{}
		// Prefer exact names, then partial names, then Spanish descriptions.
		for priority := 3; priority > 0 && len(matches) < 5; priority-- {
			for _, d := range catalog {
				if len(matches) == 5 {
					break
				}
				if loaded[d.Name] && priority != 3 {
					continue
				}
				description := ""
				if priority == 1 {
					description = botFoldText(d.Description)
				}
				for _, term := range terms {
					if (priority == 3 && d.Name == term) || (len(term) >= 3 && ((priority == 2 && strings.Contains(d.Name, term)) ||
						(priority == 1 && strings.Contains(description, term)))) {
						matches = append(matches, d.Name)
						if loaded[d.Name] {
							break
						}
						active = append(active, d)
						loaded[d.Name] = true
						break
					}
				}
			}
		}
		botCheckpointCtx(ctx, "wa_bot_tool_search_v1", "added=%d active=%d", len(active)-before, len(active))
		return botJSON(map[string]any{"available": matches}), nil
	}
	return active, caller, search
}
