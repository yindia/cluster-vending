package cloud

// Progress is what every staged delete (and sweep) reports: Done when
// nothing of it is left, else what it waits for. The controller calls the
// same Delete again on a later pass until Done; deleting what does not
// exist is Done.
type Progress struct {
	Done bool
	// Waiting is what is left, for the condition and the event ("node
	// groups", "load balancers"); empty when Done.
	Waiting string
}
