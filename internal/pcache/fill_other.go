//go:build !darwin

package pcache

// fill writes data page i.
func (c *Cache) fill(i uint32, write func([]byte)) { write(c.Page(i)) }
