package results

// WithMaxBytes sets the bound of an object's size uncompressed.
func WithMaxBytes(n int) Option { return func(o *options) { o.maxBytes = n } }

// WithCacheEntries sets how many objects the reader's own cache keeps.
func WithCacheEntries(n int) Option { return func(o *options) { o.cacheEntries = n } }
