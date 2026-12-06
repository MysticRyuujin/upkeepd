// Package service holds application logic that combines the domain rules with
// storage. Handlers stay thin; the rules live here.
package service

// SeededTaskCategory is a default offered to every new household.
//
// These ship as data rather than code so a household can rename, recolour, or
// delete any of them. The slug is what an upgrade matches on when adding new
// defaults, so a renamed category is not duplicated.
type SeededTaskCategory struct {
	Slug  string
	Name  string
	Icon  string
	Color string
}

// DefaultTaskCategories covers the areas named in the product brief, plus the
// ones every household turns out to need. Ordered as they appear in the UI.
var DefaultTaskCategories = []SeededTaskCategory{
	{Slug: "home", Name: "Home Maintenance", Icon: "house", Color: "#2563eb"},
	{Slug: "auto", Name: "Auto", Icon: "car", Color: "#dc2626"},
	{Slug: "pets", Name: "Pets", Icon: "paw-print", Color: "#ea580c"},
	{Slug: "garden", Name: "Garden & Outdoor", Icon: "sprout", Color: "#16a34a"},
	{Slug: "appliances", Name: "Appliances", Icon: "washing-machine", Color: "#7c3aed"},
	{Slug: "health", Name: "Health", Icon: "heart-pulse", Color: "#db2777"},
	{Slug: "finance", Name: "Finance & Admin", Icon: "receipt", Color: "#0891b2"},
	{Slug: "seasonal", Name: "Seasonal", Icon: "snowflake", Color: "#0284c7"},
}
