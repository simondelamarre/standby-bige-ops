// Package store keeps the small history the guardian needs across restarts:
// recent resume durations and the counters behind the caps. Losing it is harmless.
package store

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/simondelamarre/standby-bige-ops/internal/config"
)

const keepResumes = 5

// keepWakes bounds the wake history: enough to see a pattern over a few days.
const keepWakes = 50

// Wake is one wake the guardian started and who asked for it. A visit or a
// button press keeps the visitor as the tap logs it (client network, user
// agent, referer origin, host), so an operator can tell a person from a robot
// or a forgotten tab; a scheduled wake has none.
type Wake struct {
	At        time.Time `json:"at"`
	Reason    string    `json:"reason"`
	Host      string    `json:"host,omitempty"`
	UserAgent string    `json:"user_agent,omitempty"`
	Client    string    `json:"client,omitempty"`
	Referer   string    `json:"referer,omitempty"`
}

type Data struct {
	ResumeSeconds []float64 `json:"resume_seconds"`
	WakeDay       string    `json:"wake_day"`
	WakesToday    int       `json:"wakes_today"`
	Month         string    `json:"month"`
	AwakeSeconds  float64   `json:"awake_seconds"`
	// WindowAwakeAt is the last time the stack was seen awake inside an awake
	// range. A stack stopped later in the same opening was paused on purpose:
	// the schedule does not start it again, even after a guardian restart.
	WindowAwakeAt time.Time `json:"window_awake_at"`
	// Wakes are the last wakes, oldest first. The file survives the guardian
	// container, unlike its log.
	Wakes []Wake `json:"wakes,omitempty"`
}

// Store is not safe for concurrent use; the controller serialises access.
type Store struct {
	path string
	Data
}

// Open loads the store, or starts empty when the file does not exist yet.
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	b, err := config.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.Data); err != nil {
		return nil, err
	}
	return s, nil
}

// Save writes the store atomically, readable by its owner only.
func (s *Store) Save() error {
	b, err := json.MarshalIndent(s.Data, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

// AddWake keeps a wake in the history, dropping the oldest beyond keepWakes.
func (s *Store) AddWake(w Wake) {
	s.Wakes = append(s.Wakes, w)
	if n := len(s.Wakes); n > keepWakes {
		s.Wakes = s.Wakes[n-keepWakes:]
	}
}

func (s *Store) AddResume(seconds float64) {
	s.ResumeSeconds = append(s.ResumeSeconds, seconds)
	if n := len(s.ResumeSeconds); n > keepResumes {
		s.ResumeSeconds = s.ResumeSeconds[n-keepResumes:]
	}
}

// MedianResume is the median of the last resumes, if any.
func (s *Store) MedianResume() (float64, bool) {
	if len(s.ResumeSeconds) == 0 {
		return 0, false
	}
	v := append([]float64(nil), s.ResumeSeconds...)
	sort.Float64s(v)
	return v[len(v)/2], true
}

// CountWake, WakesOn, AddAwake and AwakeHours count days and months in the
// location of now: the caller passes the schedule's time zone.
func (s *Store) CountWake(now time.Time) {
	day := now.Format("2006-01-02")
	if s.WakeDay != day {
		s.WakeDay, s.WakesToday = day, 0
	}
	s.WakesToday++
}

func (s *Store) WakesOn(now time.Time) int {
	if s.WakeDay != now.Format("2006-01-02") {
		return 0
	}
	return s.WakesToday
}

func (s *Store) AddAwake(now time.Time, d time.Duration) {
	month := now.Format("2006-01")
	if s.Month != month {
		s.Month, s.AwakeSeconds = month, 0
	}
	s.AwakeSeconds += d.Seconds()
}

func (s *Store) AwakeHours(now time.Time) float64 {
	if s.Month != now.Format("2006-01") {
		return 0
	}
	return s.AwakeSeconds / 3600
}
