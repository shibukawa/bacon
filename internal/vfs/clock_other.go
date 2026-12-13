//go:build !darwin

package vfs

// clockStep is how far file times can be ahead of time.Now. Elsewhere file
// systems take their times from the same or a coarser clock.
const clockStep = 0
