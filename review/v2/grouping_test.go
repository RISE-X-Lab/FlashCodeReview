package v2

import (
	"reflect"
	"testing"
)

func TestGroupingKeepsEveryFileOnce(t *testing.T) {
	changes := []change{{path: "a.py", tokens: 23}, {path: "b.py", tokens: 7},
		{path: "c.py", tokens: 8}, {path: "d.py", tokens: 6}}
	groups, err := parseGroupingResponse(`[{"label":"shared context","files":[2,0,2,99]},{"label":"independent","files":[0,1]}]`, changes)
	if err != nil {
		t.Fatal(err)
	}
	paths := func(groups []changeGroup) [][]string {
		result := make([][]string, len(groups))
		for i, group := range groups {
			for _, file := range group.Diffs {
				result[i] = append(result[i], file.path)
			}
		}
		return result
	}
	if got := paths(groups); !reflect.DeepEqual(got, [][]string{{"c.py", "a.py"}, {"b.py"}, {"d.py"}}) {
		t.Fatalf("group partition = %v", got)
	}
	if got := paths(enforceGroupTokenBudget(groups, 30)); !reflect.DeepEqual(got, [][]string{{"c.py"}, {"a.py"}, {"b.py"}, {"d.py"}}) {
		t.Fatalf("budgeted partition = %v", got)
	}
}
