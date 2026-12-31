// SPDX-License-Identifier: MIT

package typed

import "testing"

// TestMaxIssues: a SchemaError lists MaxIssues issues and says that there
// are more.
func TestMaxIssues(t *testing.T) {
	v := &validator{}
	for i := range MaxIssues + 1 {
		if v.trunc {
			t.Fatalf("truncated at %d issues", i)
		}
		v.add(nil, "issue %d", i)
	}
	if len(v.issues) != MaxIssues || !v.trunc {
		t.Errorf("%d issues, truncated %v", len(v.issues), v.trunc)
	}
}
