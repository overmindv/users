package postgres_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Все runtime-запросы должны использовать Jet; SQL в component fixtures допустим.
func TestRepositoryUsesJetStatements(t *testing.T) {
	t.Parallel()
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	dml := regexp.MustCompile(`(?i)^\s*(SELECT|INSERT\s+INTO|UPDATE\s+[\w".]+\s+(?:AS\s+)?(?:\w+\s+)?SET|DELETE\s+FROM|WITH)\b`)
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".go") || strings.HasSuffix(file.Name(), "_test.go") {
			continue
		}
		fs := token.NewFileSet()
		src, err := parser.ParseFile(fs, file.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(src, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			value, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			if dml.MatchString(value) {
				t.Errorf("%s: строковый DML в repository", fs.Position(lit.Pos()))
			}

			return true
		})
	}
}
