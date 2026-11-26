package poc

import "testing"

func TestParseJSON(t *testing.T) {
	for _, in := range []string{
		"```json\n{\"a\": [{\"b\": \"x}\"}]}\n```",
		"{\"a\": [{\"b\": \"x\\\"]\"}\n]",
		"{\"a\": [{\"b\": \"x\"}]",
	} {
		var v struct {
			A []struct{ B string } `json:"a"`
		}
		if err := ParseJSON(in, &v); err != nil || len(v.A) != 1 {
			t.Errorf("%q: %v %+v", in, err, v)
		}
	}
}
