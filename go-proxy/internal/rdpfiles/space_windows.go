package rdpfiles

// Space reports only the two configured exchange roots. A nil reading is
// unavailable, which differs from a valid volume with zero free bytes.
type Space struct {
	Receive  *uint64 `json:"receive_free_bytes,omitempty"`
	Send     *uint64 `json:"send_free_bytes,omitempty"`
	Complete bool    `json:"complete"`
}

func (s *Store) Space() (Space, error) {
	s.life.RLock()
	defer s.life.RUnlock()
	if s.closed {
		return Space{}, ErrDenied
	}
	var v Space
	if s.receive != nil {
		if n, e := s.free(); e == nil {
			v.Receive = &n
		}
	}
	if s.send != nil {
		if n, e := s.send.freeBytes(); e == nil {
			v.Send = &n
		}
	}
	if v.Receive == nil && v.Send == nil {
		return Space{}, ErrSpace
	}
	v.Complete = v.Receive != nil && v.Send != nil
	return v, nil
}
