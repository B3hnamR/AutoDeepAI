package store

import (
	"strings"
	"time"

	"autodeepai/internal/core/model"
)

// --- API keys ---

// Keys returns a snapshot of the API keys.
//
// Elements must be copied one by one: callers read fields outside the lock (the console's safeKeyList),
// while ValidKey mutates LastUsed / Requests in place on every data-plane request. Returning live
// pool pointers would make "console open + traffic" a real data race (reproducible with -race).
func (s *Store) Keys() []*APIKey {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*APIKey, len(s.st.Keys))
	for i, k := range s.st.Keys {
		c := *k
		out[i] = &c
	}
	return out
}

// AddKey creates a key (an empty group is assigned to default).
//
// The return value is a copy: callers usually read the Key field right away to show it to the user,
// so it must not hold a live pool pointer (same rationale as Keys).
func (s *Store) AddKey(name, group string) *APIKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	group = strings.TrimSpace(group)
	if group == "" {
		group = "default"
	}
	k := &APIKey{
		Key:       "sk-" + model.RandomHex(24),
		Name:      name,
		Group:     group,
		Enabled:   true,
		CreatedAt: time.Now().Unix(),
	}
	s.st.Keys = append(s.st.Keys, k)
	c := *k
	return &c
}

// KeyGroup returns the pool group bound to a gateway key (empty string for unknown keys).
func (s *Store) KeyGroup(key string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, k := range s.st.Keys {
		if k.Key == key {
			return k.Group
		}
	}
	return ""
}

// SetKeyGroup changes the pool group bound to a key (empty string is equivalent to default).
//
// Intended for ops adjustments: e.g. after clearing the load-test group, rebind keys back to default
// to avoid "no available accounts in the group". Returns whether the key was found.
func (s *Store) SetKeyGroup(key, group string) bool {
	group = strings.TrimSpace(group)
	if group == "" {
		group = "default"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.st.Keys {
		if k.Key == key {
			k.Group = group
			return true
		}
	}
	return false
}

// DeleteKey removes a key.
func (s *Store) DeleteKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, k := range s.st.Keys {
		if k.Key == key {
			s.st.Keys = append(s.st.Keys[:i], s.st.Keys[i+1:]...)
			return true
		}
	}
	return false
}

// ToggleKey enables/disables a key.
func (s *Store) ToggleKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.st.Keys {
		if k.Key == key {
			k.Enabled = !k.Enabled
			return true
		}
	}
	return false
}

// ValidKey validates a key and updates its counters.
func (s *Store) ValidKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.st.Keys {
		if k.Key == key && k.Enabled {
			k.LastUsed = time.Now().Unix()
			k.Requests++
			return true
		}
	}
	return false
}

// HasKeys reports whether any key has been issued.
func (s *Store) HasKeys() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.st.Keys) > 0
}
