package repolock

// record returns a copy of the on-disk record for this lock.
func (l *lock) record() record {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rec
}
