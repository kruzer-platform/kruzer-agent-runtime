package patch

// The tests see git stopped by its limit of CPU without waiting for the real one.
func init() { limits.Seconds, maxWrittenBytes = 4, 10<<20 }
