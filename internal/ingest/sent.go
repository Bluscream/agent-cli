package ingest

import "hash/maphash"

// sentPoints remembers, for the life of one watch, what this process has
// already stored for each conversation, so a pass sends only the points that
// are new or different.
//
// A conversation is re-read whole whenever it changes, and in a live thread
// that is every pass: without this, each new turn re-sent every earlier one —
// several thousand points, and megabytes, a minute for a long thread.
//
// It is deliberately not persisted. What it asserts is "this process stored
// that point", which is only known to the process; a fresh start sends a
// changed conversation in full once, exactly as before.
type sentPoints struct {
	seed maphash.Seed
	// hashes holds, per conversation, one hash per point in turn order.
	hashes map[string][]uint64
}

func newSentPoints() *sentPoints {
	return &sentPoints{seed: maphash.MakeSeed(), hashes: make(map[string][]uint64)}
}

// hash covers the point's identity as well as its payload, so a point that
// moved to a different position is never mistaken for the one stored there.
func (s *sentPoints) hash(point Point) uint64 {
	return maphash.Comparable(s.seed, struct {
		id      string
		payload Payload
	}{point.ID, point.Payload})
}

// pending returns the points not known to be stored as they are now. A nil
// receiver knows nothing and returns them all.
func (s *sentPoints) pending(key string, points []Point) []Point {
	if s == nil {
		return points
	}
	known := s.hashes[key]
	var pending []Point
	for i, point := range points {
		if i >= len(known) || known[i] != s.hash(point) {
			pending = append(pending, point)
		}
	}
	return pending
}

// stored records that every one of points is now in the collection.
func (s *sentPoints) stored(key string, points []Point) {
	if s == nil {
		return
	}
	hashes := make([]uint64, len(points))
	for i, point := range points {
		hashes[i] = s.hash(point)
	}
	s.hashes[key] = hashes
}
