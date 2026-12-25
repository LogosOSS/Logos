package effort

import (
	"log"
	"maps"
	"sync"
)

// Cache retains model-specific scales for the lifetime of a serving process.
// Callers choose a key scoped to the deployments they route.
type Cache[K comparable] struct{ scales sync.Map }

func (c *Cache[K]) Load(key K) Scale {
	raw, _ := c.scales.Load(key)
	scale, _ := raw.(Scale)
	return scale
}

// Learn reports only changes, including when a redeployment replaces a scale.
func (c *Cache[K]) Learn(key K, scale Scale) bool {
	if len(scale) == 0 {
		return false
	}
	raw, _ := c.scales.Swap(key, scale)
	previous, _ := raw.(Scale)
	if maps.Equal(previous, scale) {
		return false
	}
	log.Printf("Learned reasoning effort scale with %d levels", len(scale))
	return true
}
