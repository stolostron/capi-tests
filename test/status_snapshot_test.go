package test

import "testing"

func TestStatusSnapshot_Changed(t *testing.T) {
	s := NewStatusSnapshot()

	steps := []struct {
		key, text string
		want      bool
	}{
		{"infra", "a", true},  // first print always happens
		{"infra", "a", false}, // unchanged: suppressed
		{"infra", "a", false}, // still unchanged
		{"infra", "b", true},  // change: printed again
		{"infra", "b", false}, // unchanged after change
		{"other", "b", true},  // keys are independent
		{"infra", "a", true},  // reverting counts as a change
	}
	for i, step := range steps {
		if got := s.Changed(step.key, step.text); got != step.want {
			t.Errorf("step %d Changed(%q, %q) = %v, want %v", i, step.key, step.text, got, step.want)
		}
	}
}
