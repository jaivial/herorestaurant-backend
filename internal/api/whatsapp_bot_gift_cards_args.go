package api

import (
	"encoding/json"
	"strconv"
	"strings"

	"preactvillacarmen/internal/giftcards"
)

// Coordination id: wa_bot_gift_cards_v1 (lenient_args) - prod 2026-11-30 22:30:
// save_product failed 4 times in a row with "argumentos ilegibles" and the
// model never learned why. Models send numbers/booleans as strings or menus
// as plain names; those are coerced, and a still-unreadable input returns the
// decoder error so the model can fix the call.

var giftCardsBotIntFields = map[string]bool{
	"priceCents": true, "peoplePerCard": true, "validityMonths": true, "maxPerOrder": true,
	"stock": true, "sortOrder": true, "id": true,
}

var giftCardsBotBoolFields = map[string]bool{
	"allowDateSelection": true, "requireDateSelection": true, "allowHolidays": true,
	"isActive": true, "archived": true, "soldOut": true, "noindex": true, "jsonldEnabled": true,
}

// decodeGiftCardsBotArgs decodes strictly first and, on failure, retries with
// coerced scalar types. The returned error is the strict decoder error.
func decodeGiftCardsBotArgs(input json.RawMessage, a *giftCardsBotArgs) error {
	_, err := decodeGiftCardsBotArgsRaw(input, a)
	return err
}

// decodeGiftCardsBotArgsRaw also returns the (coerced) product JSON exactly as
// sent, so an edit can be merged over the stored product (only the fields the
// model sent change).
func decodeGiftCardsBotArgsRaw(input json.RawMessage, a *giftCardsBotArgs) (json.RawMessage, error) {
	err := json.Unmarshal(input, a)
	if err == nil {
		var only struct {
			Product json.RawMessage `json:"product"`
		}
		_ = json.Unmarshal(input, &only)
		return only.Product, nil
	}
	var raw map[string]any
	if json.Unmarshal(input, &raw) != nil {
		return nil, err
	}
	for _, k := range []string{"product_id", "order_id", "page"} {
		raw[k] = giftCardsBotCoerceInt(raw[k])
	}
	if v, ok := raw["product"].(string); ok { // product sent as a JSON string
		var obj map[string]any
		if json.Unmarshal([]byte(v), &obj) == nil {
			raw["product"] = obj
		}
	}
	if p, ok := raw["product"].(map[string]any); ok {
		giftCardsBotCoerceObject(p)
		if seo, ok := p["seo"].(map[string]any); ok {
			giftCardsBotCoerceObject(seo)
		} else if _, has := p["seo"]; has {
			delete(p, "seo") // a string/array seo is unusable; the merge keeps the stored one
		}
		if menus, ok := p["menus"].([]any); ok {
			kept := []any{}
			for _, m := range menus {
				if obj, isObj := m.(map[string]any); isObj {
					obj["id"] = giftCardsBotCoerceInt(obj["id"]) // {"id":"2"}
					kept = append(kept, m)
				}
			}
			p["menus"] = kept
		}
		if ids, ok := p["menuIds"].([]any); ok {
			for i := range ids {
				if m, isObj := ids[i].(map[string]any); isObj { // [{id:3,name:…}]
					ids[i] = m["id"]
				}
				ids[i] = giftCardsBotCoerceInt(ids[i])
			}
		}
		for _, k := range []string{"menuIds", "holidayExceptions", "menus"} {
			// MiniMax sometimes serialises arrays as {"item": "1"} or {"item": ["1","2"]}.
			if m, ok := p[k].(map[string]any); ok && len(m) == 1 {
				for _, v := range m {
					if list, isList := v.([]any); isList {
						p[k] = list
					} else {
						p[k] = []any{v}
					}
				}
			}
		}
		if ids, ok := p["menuIds"].([]any); ok {
			for i := range ids {
				ids[i] = giftCardsBotCoerceInt(ids[i])
			}
		}
		if menus, ok := p["menus"].([]any); ok { // after unwrapping {"item": …}
			kept := []any{}
			for _, m := range menus {
				if obj, isObj := m.(map[string]any); isObj {
					obj["id"] = giftCardsBotCoerceInt(obj["id"])
					kept = append(kept, obj)
				}
			}
			p["menus"] = kept
		}
		if list, ok := p["holidayExceptions"].([]any); ok {
			for i := range list {
				if m, isObj := list[i].(map[string]any); isObj { // [{date:"2026-12-25"}]
					list[i] = m["date"]
				}
			}
		}
		if s, ok := p["holidayExceptions"].(string); ok { // "2026-12-25, 2026-12-31" or ""
			list := []any{}
			for _, d := range strings.Split(s, ",") {
				if d = strings.TrimSpace(d); d != "" {
					list = append(list, d)
				}
			}
			p["holidayExceptions"] = list
		}
	}
	fixed, mErr := json.Marshal(raw)
	if mErr != nil {
		return nil, err
	}
	*a = giftCardsBotArgs{}
	if err2 := json.Unmarshal(fixed, a); err2 != nil {
		return nil, err2 // what is still wrong after coercion
	}
	var prod json.RawMessage
	if p, ok := raw["product"]; ok && p != nil {
		prod, _ = json.Marshal(p)
	}
	return prod, nil
}

// mergeGiftCardsBotProduct overlays the sent product JSON on the stored one:
// omitted fields (slug, SEO, image, menus…) keep their current value.
func mergeGiftCardsBotProduct(current giftcards.Product, sent json.RawMessage) (*giftcards.ProductInput, error) {
	base := giftcards.ProductInput{Product: current}
	if len(sent) == 0 {
		return &base, nil
	}
	if err := json.Unmarshal(sent, &base); err != nil {
		return nil, err
	}
	return &base, nil
}

func giftCardsBotCoerceObject(obj map[string]any) {
	for k, v := range obj {
		switch {
		case giftCardsBotIntFields[k]:
			obj[k] = giftCardsBotCoerceInt(v)
		case giftCardsBotBoolFields[k]:
			if s, ok := v.(string); ok {
				b, err := strconv.ParseBool(strings.TrimSpace(s))
				obj[k] = err == nil && b
			}
		}
	}
}

func giftCardsBotCoerceInt(v any) any {
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" || strings.EqualFold(s, "null") {
			return nil
		}
		if n, err := strconv.ParseFloat(s, 64); err == nil {
			return int64(n)
		}
		return nil
	case float64:
		return int64(t)
	}
	return v
}
