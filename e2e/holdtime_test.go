// SPDX-License-Identifier: MIT

package e2e

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
)

// TestHoldTimesAreChosen: every controller of a test here names its data
// hold time. The default, 40 ms, is shorter than a stall of a CI runner,
// which then ends the AR in the middle of a test about something else (see
// stallHold and expiryHold).
func TestHoldTimesAreChosen(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("%d files, %v", len(files), err)
	}
	fs, seen := token.NewFileSet(), 0
	for _, name := range files {
		f, err := parser.ParseFile(fs, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if typ, ok := lit.Type.(*ast.SelectorExpr); !ok || typ.Sel.Name != "DeviceConfig" {
				return true
			}
			seen++
			for _, e := range lit.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "DataHoldFactor" {
						return true
					}
				}
			}
			t.Errorf("%s: a DeviceConfig without DataHoldFactor", fs.Position(lit.Pos()))
			return true
		})
	}
	if seen < 20 {
		t.Errorf("%d DeviceConfigs found", seen)
	}
}
