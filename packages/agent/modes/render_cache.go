package modes

// chatCacheKey captures every input that changes the built chat rows. A
// cached entry is reused only while the key is unchanged.
type chatCacheKey struct {
	cols                 int
	agentRev             uint64
	archiveRev           uint64
	statusOK             string
	statusFaded          bool
	statusErr            string
	help                 string
	sessionInfo          string
	extNotes             string
	extStatuses          string
	extWidgets           string
	reloadErrors         string
	updateAvailable      bool
	updateCurrent        string
	updateLatest         string
	updateURL            string
	welcomeShowVer       bool
	expandAll            bool
	tailLimit            int
	planRev              uint64
	nestedRecapRev       uint64
	renderedMessageCount int
	viewCacheRev         uint64
}

// chatRenderCache groups the two chat row caches. It has no lock of its own:
// Interactive.mu guards it like the rest of the render state.
type chatRenderCache struct {
	// full stores the built transcript/status-note rows for idle frames.
	// Editor typing changes only the bottom input region, so reusing it
	// avoids copying/walking/reassembling a long session on every keypress.
	full chatRows
	// stable contains only transcript/startup rows. Live streaming, tool
	// overlays, and errors are appended separately so spinner/progress
	// frames can reuse finalized chat while a turn is busy.
	stable chatRows
}

// invalidate drops both caches so the next frame rebuilds every row.
func (c *chatRenderCache) invalidate() {
	c.full.invalidate()
	c.stable.invalidate()
}

// chatRows is one cached set of chat rows and the key it was built for.
type chatRows struct {
	rows  []string
	key   chatCacheKey
	valid bool
}

// lookup returns a copy of the cached rows when they were built for key.
func (c *chatRows) lookup(key chatCacheKey) ([]string, bool) {
	if !c.valid || c.key != key {
		return nil, false
	}
	return append([]string(nil), c.rows...), true
}

// store caches a copy of rows under key, reusing the existing buffer.
func (c *chatRows) store(key chatCacheKey, rows []string) {
	c.rows = append(c.rows[:0], rows...)
	c.key = key
	c.valid = true
}

func (c *chatRows) invalidate() { c.valid = false }
