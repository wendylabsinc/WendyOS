package twin

import "strings"

// Live observations and outstanding orders belong to the frame in which they
// were made. A retry or late response may only retire that exact frame.
func (s *Server) retireFrame(id, revision string) {
	frame := strings.ToLower(id + "/" + revision)
	s.people.mu.Lock()
	delete(s.people.rooms, frame)
	delete(s.people.observations, frame)
	s.people.mu.Unlock()
	if c := s.G1; c != nil {
		c.mu.Lock()
		if run := c.active; run != nil && strings.EqualFold(run.status.Frame, frame) {
			run.cancel()
		}
		c.mu.Unlock()
	}
	s.retireGo2Frame(frame)
}
