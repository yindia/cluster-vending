package catalog

// InstanceShape is the size of an instance type the sizing rule knows.
func InstanceShape(instanceType string) (Shape, bool) {
	s, ok := instanceShapes[instanceType]
	return s, ok
}
