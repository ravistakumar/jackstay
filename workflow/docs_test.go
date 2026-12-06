package workflow

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

// block returns the text between the first start after from in doc and the
// end that follows it, or fails the test.
func block(t *testing.T, file, doc, from, start, end string) string {
	t.Helper()
	i := strings.Index(doc, from)
	if i < 0 {
		t.Fatalf("%s: %q not found", file, from)
	}
	j := strings.Index(doc[i:], start)
	if j < 0 {
		t.Fatalf("%s: %q not found after %q", file, start, from)
	}
	rest := doc[i+j+len(start):]
	k := strings.Index(rest, end)
	if k < 0 {
		t.Fatalf("%s: unterminated block after %q", file, start)
	}
	return rest[:k]
}

func readDoc(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The examples in the documentation parse, and the YAML and JSON forms of
// the usage guide's example are the same workflow.
func TestDocExamples(t *testing.T) {
	const usage = "../docs/usage.md"
	u := readDoc(t, usage)
	y := block(t, usage, u, "## Writing a workflow", "```yaml\n", "```")
	j := block(t, usage, u, "The same workflow in JSON:", "```json\n", "```")
	fromYAML, err := Parse("usage.yaml", []byte(y))
	if err != nil {
		t.Fatalf("the YAML example in %s: %v", usage, err)
	}
	fromJSON, err := Parse("usage.json", []byte(j))
	if err != nil {
		t.Fatalf("the JSON example in %s: %v", usage, err)
	}
	if !reflect.DeepEqual(fromYAML, fromJSON) {
		t.Errorf("the YAML and JSON examples in %s differ:\n%+v\n%+v", usage, fromYAML, fromJSON)
	}

	// Every other workflow the guide shows parses too.
	n := 0
	for _, fence := range []string{"```json\n", "```yaml\n"} {
		for rest := u; ; {
			i := strings.Index(rest, fence)
			if i < 0 {
				break
			}
			rest = rest[i+len(fence):]
			body, _, ok := strings.Cut(rest, "```")
			if !ok {
				t.Fatalf("%s: unterminated %q block", usage, fence)
			}
			name := "usage.json"
			if strings.HasPrefix(fence, "```yaml") {
				name = "usage.yaml"
			}
			if !strings.Contains(body, "version") || !strings.Contains(body, "stages") {
				continue
			}
			n++
			if _, err := Parse(name, []byte(body)); err != nil {
				t.Errorf("a workflow in %s does not parse: %v\n%s", usage, err, body)
			}
		}
	}
	if n < 3 {
		t.Errorf("found %d workflows in %s, want at least 3", n, usage)
	}

	const readme = "../README.md"
	r := readDoc(t, readme)
	ry := block(t, readme, r, "cat > .jackstay/workflow.yaml", "<<'EOF'\n", "\nEOF\n")
	if _, err := Parse("readme.yaml", []byte(ry)); err != nil {
		t.Errorf("the YAML example in %s: %v", readme, err)
	}
}
