package api

// Coordination id: merchant_product_identity_v1 - every schema.org Product the
// site emits goes through withProductIdentity, so it always carries brand, sku
// and mpn. Search Console's merchant listings report "No global identifier
// provided (e.g. GTIN or brand)" when a Product has no identifier; gift cards
// and wines sold here have no GTIN, and brand + mpn is the identifier Google
// accepts instead. Frontend mirror: preactvillacarmen
// frontend/src/lib/seo/productIdentity.ts (same brand, same code prefixes).
const seoSiteBrand = "Alquería Villa Carmen"

// Product code prefix. A code is prefix + database id: stable across renames
// and slug changes, unique per catalog. Wines use AVC-WINE- (frontend only).
const seoProductCodeGiftCard = "AVC-GC-"

// withProductIdentity sets brand (falls back to the restaurant), sku and mpn on
// a schema.org Product map and returns it.
func withProductIdentity(ld map[string]any, brand, code string) map[string]any {
	ld["brand"] = map[string]any{"@type": "Brand", "name": firstNonEmpty(brand, seoSiteBrand)}
	if code != "" {
		ld["sku"], ld["mpn"] = code, code
	}
	return ld
}
