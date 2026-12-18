package runnerplugin

// Paths returns what the framework runs for each test case: the selector
// value for selector test cases, otherwise the path.
func Paths(testCases []TestCase) []string {
	paths := make([]string, len(testCases))
	for i, tc := range testCases {
		if tc.Format == FormatSelector {
			paths[i] = tc.Value
		} else {
			paths[i] = tc.Path
		}
	}
	return paths
}

// TestCasesFromPaths returns a test case for each path.
func TestCasesFromPaths(paths []string) []TestCase {
	testCases := make([]TestCase, len(paths))
	for i, path := range paths {
		testCases[i] = TestCase{Path: path}
	}
	return testCases
}

// TestIdentifier is the default key bktest tracks a test with across
// attempts: its scope, name and path.
func TestIdentifier(tc TestCase) string {
	return tc.Scope + "/" + tc.Name + "/" + tc.Path
}
