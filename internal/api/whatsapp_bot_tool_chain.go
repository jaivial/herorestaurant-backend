package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Coordination id: wa_bot_tool_chain_v1. One privileged custom tool runs an
// ordered batch of other custom tools through the SAME executor, so grants,
// write guards, tenant scope and delivery policies cannot be bypassed. A step
// may feed any JSON value from a previous result into a later input with
// {"$ref":"step_id.path.to.value"}; independent steps simply omit refs.
const botToolChainMaxCalls = 20

var botToolChainIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)

type botToolChainCall struct {
	ID     string          `json:"id"`
	Name   string          `json:"name"`
	Input  json.RawMessage `json:"input"`
	Fields []string        `json:"fields,omitempty"`
}

// The same orchestrator is a first-class Forky tool in the backoffice. Nested
// calls go through assistantExecuteTool, retaining the caller's ACL and audit.
func init() {
	def := botToolChainDef()
	assistantToolRegistry = append(assistantToolRegistry, assistantTool{
		Name: def.Name, Description: def.Description, Schema: def.InputSchema,
		Section: assistantSessionSection, BackofficeOnly: true,
		Handler: func(s *Server, ctx context.Context, rid int, input json.RawMessage) (string, error) {
			return s.botToolChain(ctx, func(ctx context.Context, name string, input json.RawMessage) (string, error) {
				// A chain runs within ONE model action: there is no human turn in
				// which to approve a token returned by an earlier step. Keep Forky
				// chains read-only; WhatsApp writes retain panel_change/direct policy.
				def, known := assistantToolLookup(name)
				if name == "admin_call" || known && (def.Write || def.Confirm) {
					return botJSON(map[string]any{"error": "en Forky, tool_chain solo ejecuta lecturas: las escrituras requieren una confirmación humana en una llamada separada", "terminal": true}), nil
				}
				return s.assistantExecuteTool(ctx, rid, name, input)
			}, input)
		},
	})
}

func botToolChainDef() botToolDef {
	return botToolDef{
		Name: "tool_chain",
		Description: "Ejecuta hasta 20 custom tools en UNA llamada, en orden, usando los mismos permisos y guardas que una llamada individual. Úsala para varias lecturas/escrituras (por ejemplo crear varios cafés) sin gastar una iteración por elemento. " +
			`calls: [{id, name, input, fields?}]. Usa ids únicos; sin envíos ni recursión. En input usa {"$ref":"paso.ruta.0.valor"} sobre resultados completos anteriores. En get_date_overview pide solo campos necesarios con fields, p.ej. ["morning_hours","night_hours"]. same_as indica el id de una lectura idéntica ya devuelta. Reintenta solo pasos fallidos, nunca repitas escrituras correctas.`,
		InputSchema: botSchema(`{"type":"object","additionalProperties":false,"properties":{"calls":{"type":"array","minItems":1,"maxItems":20,"items":{"type":"object","additionalProperties":false,"properties":{"id":{"type":"string"},"name":{"type":"string"},"input":{"type":"object"},"fields":{"type":"array","items":{"type":"string"}}},"required":["id","name","input"]}}},"required":["calls"]}`),
	}
}

func (s *Server) botToolChain(ctx context.Context, exec botToolExecutor, input json.RawMessage) (string, error) {
	var in struct {
		Calls json.RawMessage `json:"calls"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return botJSON(map[string]any{"error": "argumentos de tool_chain ilegibles (JSON inválido o cortado): " + err.Error() + ". Envía menos llamadas por cadena y vuelve a intentarlo."}), nil
	}
	calls, err := botToolChainParseCalls(in.Calls)
	if err != nil {
		return botJSON(map[string]any{"error": err.Error()}), nil
	}
	if len(calls) == 0 {
		return botJSON(map[string]any{"error": "calls debe contener al menos una llamada"}), nil
	}
	if len(calls) > botToolChainMaxCalls {
		return botJSON(map[string]any{"error": fmt.Sprintf("demasiadas llamadas: máximo %d", botToolChainMaxCalls)}), nil
	}

	type stepResult struct {
		Index  int             `json:"index"`
		ID     string          `json:"id"`
		Name   string          `json:"name"`
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result,omitempty"`
		SameAs string          `json:"same_as,omitempty"`
		Error  string          `json:"error,omitempty"`
	}
	results := make([]stepResult, 0, len(calls))
	outputs := make(map[string]any, len(calls))
	seen := make(map[string]bool, len(calls))
	// wa_bot_chain_reuse_v1: only within a contiguous run of public date reads.
	// Any other tool may mutate state or require fresh authorization.
	reads := make(map[string]int)
	succeeded := 0
	terminal := false
	for i, call := range calls {
		call.ID = strings.TrimSpace(call.ID)
		call.Name = strings.TrimSpace(call.Name)
		result := stepResult{Index: i, ID: call.ID, Name: call.Name}
		var resolved json.RawMessage
		var err error
		switch {
		case !botToolChainIDRe.MatchString(call.ID):
			err = errors.New("id inválido: usa 1-40 letras, números, _ o -")
		case seen[call.ID]:
			err = errors.New("id duplicado")
		case call.Name == "" || call.Name == "tool_chain" || botDeliveryTools[call.Name]:
			err = errors.New("name debe ser otra herramienta de datos o acciones; no se permiten tool_chain ni envíos")
		default:
			seen[call.ID] = true
			resolved, err = botToolChainResolve(call.Input, outputs)
		}
		started := time.Now()
		var key string
		switch call.Name {
		case "get_date_overview", "get_day_schedule", "check_day_capacity", "check_availability_for_party":
			if err == nil && ctx.Err() == nil {
				key = call.Name + ":" + string(resolved) + ":" + botJSON(call.Fields)
				if index, found := reads[key]; found {
					prior := results[index]
					result.OK, result.SameAs = true, prior.ID
					outputs[call.ID] = outputs[prior.ID]
					results = append(results, result)
					succeeded++
					botCheckpointCtx(ctx, "wa_bot_chain_reuse_v1", "index=%d source=%d tool=%s bytes_reused=%d", i, index, call.Name, len(prior.Result))
					continue
				}
			}
		default:
			clear(reads)
		}
		var out string
		if err == nil {
			out, err = exec(ctx, call.Name, resolved)
		}
		if out == "" && err != nil {
			out = botJSON(map[string]any{"error": err.Error()})
		}
		var decoded any
		if json.Unmarshal([]byte(out), &decoded) != nil {
			decoded = map[string]any{"text": out}
			out = botJSON(decoded)
		}
		result.Result = json.RawMessage(out)
		result.OK = err == nil && !botResultFailed(out)
		if err != nil {
			result.Error = err.Error()
		}
		if result.OK {
			succeeded++
			outputs[call.ID] = decoded
			// The overview can succeed with partial data after a database error.
			data, _ := decoded.(map[string]any)
			if key != "" && data["date"] != nil && (call.Name != "get_date_overview" || (data["open"] != nil && data["free_seats"] != nil)) {
				reads[key] = i
			}
		} else if botToolTerminal(out) {
			terminal = true
		}
		// wa_bot_chain_fields_v1: project only the model-facing copy, never $ref or writes.
		if result.OK && call.Name == "get_date_overview" && len(call.Fields) > 0 {
			if data, ok := decoded.(map[string]any); ok {
				result.Result = botDateProjection(data, call.Fields, result.Result)
				botCheckpointCtx(ctx, "wa_bot_chain_fields_v1", "index=%d bytes_in=%d bytes_out=%d", i, len(out), len(result.Result))
			}
		}
		results = append(results, result)
		botCheckpointCtx(ctx, "wa_bot_tool_chain_v1", "index=%d id=%s tool=%s ok=%t ms=%d", i, call.ID, call.Name, result.OK, time.Since(started).Milliseconds())
	}
	response := map[string]any{"tool": "tool_chain", "count": len(results), "succeeded": succeeded, "results": results}
	if terminal {
		response["terminal"] = true
	}
	return botJSON(response), nil
}

func botDateProjection(data map[string]any, fields []string, original json.RawMessage) json.RawMessage {
	selected := map[string]any{}
	for _, key := range fields {
		value, ok := data[key]
		if !ok {
			return original
		}
		selected[key] = value
	}
	for _, key := range []string{"date", "open", "is_past", "is_today", "fits_party", "free_seats", "is_special_date", "instruction", "whatsapp_booking_allowed", "asks_mobility"} {
		if value, ok := data[key]; ok {
			selected[key] = value
		}
	}
	return json.RawMessage(botJSON(selected))
}

// botToolChainParseCalls accepts calls as a JSON array or as a string holding
// that array: models sometimes stringify nested arrays (wa_bot_flexible_types_v1).
// Each call's input may likewise arrive as a JSON string.
func botToolChainParseCalls(raw json.RawMessage) ([]botToolChainCall, error) {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return nil, errors.New("calls debe contener al menos una llamada")
	}
	if raw[0] == '"' {
		var inner string
		if err := json.Unmarshal(raw, &inner); err != nil {
			return nil, errors.New("calls ilegible: " + err.Error())
		}
		raw = json.RawMessage(inner)
	}
	var calls []botToolChainCall
	if err := json.Unmarshal(raw, &calls); err != nil {
		return nil, errors.New("calls debe ser un array de {id, name, input}: " + err.Error())
	}
	for i := range calls {
		in := strings.TrimSpace(string(calls[i].Input))
		if strings.HasPrefix(in, "\"") {
			var inner string
			if json.Unmarshal(calls[i].Input, &inner) == nil && json.Valid([]byte(inner)) {
				calls[i].Input = json.RawMessage(inner)
			}
		}
	}
	return calls, nil
}

// botToolChainResolve substitutes exact {$ref:...} objects recursively. All
// other objects and arrays retain their shape, so refs can fill one field of a
// normal tool input without stringifying structured data.
func botToolChainResolve(raw json.RawMessage, outputs map[string]any) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage(`{}`), nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, errors.New("input JSON inválido")
	}
	resolved, err := botToolChainResolveValue(value, outputs)
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(resolved)
	return json.RawMessage(out), err
}

func botToolChainResolveValue(value any, outputs map[string]any) (any, error) {
	switch v := value.(type) {
	case map[string]any:
		if len(v) == 1 {
			if ref, ok := v["$ref"].(string); ok {
				return botToolChainLookup(ref, outputs)
			}
		}
		out := make(map[string]any, len(v))
		for key, item := range v {
			resolved, err := botToolChainResolveValue(item, outputs)
			if err != nil {
				return nil, err
			}
			out[key] = resolved
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			resolved, err := botToolChainResolveValue(item, outputs)
			if err != nil {
				return nil, err
			}
			out[i] = resolved
		}
		return out, nil
	default:
		return value, nil
	}
}

func botToolChainLookup(ref string, outputs map[string]any) (any, error) {
	parts := strings.Split(strings.Trim(strings.TrimSpace(ref), "."), ".")
	if len(parts) == 0 || parts[0] == "" {
		return nil, errors.New("$ref vacía")
	}
	value, ok := outputs[parts[0]]
	if !ok {
		return nil, fmt.Errorf("$ref apunta a un paso anterior desconocido: %s", parts[0])
	}
	for _, part := range parts[1:] {
		switch current := value.(type) {
		case map[string]any:
			value, ok = current[part]
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(current) {
				return nil, fmt.Errorf("$ref tiene un índice inválido: %s", part)
			}
			value, ok = current[index], true
		default:
			ok = false
		}
		if !ok {
			return nil, fmt.Errorf("$ref no existe: %s", ref)
		}
	}
	return value, nil
}
