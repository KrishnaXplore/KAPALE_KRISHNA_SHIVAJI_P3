package generator

import (
	"encoding/json"
	"fmt"
	"slices"
)

// CatalogJSON is the menu catalog (NumCategories × SKUsPerCategory items,
// CatalogItem attributes) as a catalog v1 document, priced at branches
// B00..B19 with CatalogItem's price, in timezone tz. The pricing corpora's
// carts (PricingInput) are priced lines of this catalog at B00.
func CatalogJSON(tz string) []byte {
	type attr struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	type price struct {
		Branch    string `json:"branch"`
		UnitPrice int64  `json:"unit_price"`
	}
	type item struct {
		SKU        string   `json:"sku"`
		Category   string   `json:"category"`
		Brand      string   `json:"brand"`
		Tags       []string `json:"tags"`
		Attributes []attr   `json:"attributes"`
		Prices     []price  `json:"prices"`
	}
	var items []item
	for c := 0; c < NumCategories; c++ {
		for s := 0; s < SKUsPerCategory; s++ {
			it := CatalogItem(c, s)
			out := item{SKU: it.SKU, Category: it.Category, Brand: it.Brand, Tags: []string{}, Attributes: []attr{}}
			for _, t := range it.Tags { // tags are a set; CatalogItem can repeat one
				if !slices.Contains(out.Tags, t) {
					out.Tags = append(out.Tags, t)
				}
			}
			for _, a := range it.Attrs {
				out.Attributes = append(out.Attributes, attr{a.Name, a.Value})
			}
			for b := 0; b < 20; b++ {
				out.Prices = append(out.Prices, price{fmt.Sprintf("B%02d", b), it.UnitPrice})
			}
			items = append(items, out)
		}
	}
	b, err := json.Marshal(map[string]any{"schema_version": 1, "timezone": tz, "items": items})
	if err != nil {
		panic(err)
	}
	return b
}
