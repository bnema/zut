package modes

// PlanStatus reports the session-scoped plan counters along with the number of
// reconstructed per-call checklist snapshots. Hosts and tests read the plan
// view through it instead of reaching into the private render state.
func (i *Interactive) PlanStatus() (current, total, snapshots int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.planCurrent, i.planTotal, len(i.planSnapshots)
}
