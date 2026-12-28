package dag

import "testing"

// Hold takes the nodes that are not due (backing off after a failure) out
// of what the step acts on; they and their dependents wait.
func TestHold(t *testing.T) {
	s := Step{Create: []string{"a", "b"}, Update: []string{"c"}, Delete: []string{"d", "e"}, Waiting: []string{"x"}}

	held := s.Hold(func(name string) bool { return name == "a" || name == "d" })

	check(t, "create", held.Create, []string{"a"})
	check(t, "update", held.Update, nil)
	check(t, "delete", held.Delete, []string{"d"})
	check(t, "backing off", held.BackingOff, []string{"b", "c", "e"})
	check(t, "waiting kept", held.Waiting, []string{"x"})
	check(t, "the original is unchanged", s.Create, []string{"a", "b"})
}
