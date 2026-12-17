package domain

import "fmt"

// Product is a system of the platform with its own backend, which a tenant may
// or may not use (ADR 0008). The values are the ones the "products" claim carries.
type Product string

const (
	ProductSMtrack Product = "smtrack"
	// ProductLegacy is the earlier SMtrack system. It is unrelated to
	// Tenant.Legacy, which marks a migrated record.
	ProductLegacy Product = "legacy"
	ProductTlog   Product = "tlog"
)

// AllProducts lists every product in the order they are presented.
func AllProducts() []Product {
	return []Product{ProductSMtrack, ProductLegacy, ProductTlog}
}

// NormalizeProducts drops duplicates and puts products in the order of
// AllProducts. It rejects a product this service does not know.
func NormalizeProducts(products []Product) ([]Product, error) {
	wanted := map[Product]bool{}
	for _, p := range products {
		wanted[p] = true
	}
	out := []Product{}
	for _, p := range AllProducts() {
		if wanted[p] {
			out = append(out, p)
			delete(wanted, p)
		}
	}
	for p := range wanted {
		return nil, fmt.Errorf("invalid product: %s", p)
	}
	return out, nil
}

// ProductsFor is what a user of tier may use: the system-wide tiers work across
// tenants and get every product, everyone else what their tenant has.
func ProductsFor(tier Tier, tenant *Tenant) []Product {
	if tier == TierSuper || tier == TierService {
		return AllProducts()
	}
	if tenant == nil || tenant.Products == nil {
		return []Product{}
	}
	return tenant.Products
}
