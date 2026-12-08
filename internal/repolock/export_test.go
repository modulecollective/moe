package repolock

// record returns a copy of the on-disk record for this lock.
func (l *Lock) record() Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rec
}
