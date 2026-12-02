package session

import "slices"

// SetNamedRoles replaces Meta.NamedRoles with roles (nil clears them). It
// skips the write when nothing changes and returns the list it replaced.
func (s *Store) SetNamedRoles(id string, roles []string) (previous []string, err error) {
	err = s.withLock(func() error {
		// The cached metadata answers the common case (nothing named, before
		// or now) without reading the transcript.
		meta, err := s.metaLocked(id)
		if err != nil {
			return err
		}
		if slices.Equal(meta.NamedRoles, roles) {
			previous = slices.Clone(meta.NamedRoles)
			return nil
		}
		d, err := s.readForWrite(id)
		if err != nil {
			return err
		}
		previous = slices.Clone(d.Meta.NamedRoles)
		if slices.Equal(d.Meta.NamedRoles, roles) {
			return nil
		}
		d.Meta.NamedRoles = nil
		if len(roles) > 0 {
			d.Meta.NamedRoles = slices.Clone(roles)
		}
		return s.write(d)
	})
	return
}

// TakeNamedRole removes role from Meta.NamedRoles, reading the stored list
// under the store lock, and reports whether it was there. Of concurrent
// takes of one role (in any process) only one gets true.
func (s *Store) TakeNamedRole(id, role string) (taken bool, err error) {
	err = s.withLock(func() error {
		// A stale cache can only miss a role (a refusal); a hit is checked on disk.
		if meta, err := s.metaLocked(id); err != nil || role == "" || !slices.Contains(meta.NamedRoles, role) {
			return err
		}
		d, err := s.readForWrite(id)
		if err != nil {
			return err
		}
		if !slices.Contains(d.Meta.NamedRoles, role) {
			return nil
		}
		rest := slices.DeleteFunc(slices.Clone(d.Meta.NamedRoles), func(r string) bool { return r == role })
		d.Meta.NamedRoles = nil
		if len(rest) > 0 {
			d.Meta.NamedRoles = rest
		}
		if err := s.write(d); err != nil {
			return err
		}
		taken = true
		return nil
	})
	return
}
