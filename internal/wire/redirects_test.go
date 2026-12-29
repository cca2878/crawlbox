package wire

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDescriptorVersionsAndRedirectPresence(t *testing.T) {
	for _, tc := range []struct {
		descriptor string
		valid      bool
		ruleCount  int
	}{
		{`{"abi":1}`, true, -1},
		{`{"abi":1,"redirects":[]}`, false, 0},
		{`{"abi":2}`, true, -1},
		{`{"abi":2,"redirects":[]}`, true, 0},
		{`{"abi":2,"redirects":[{"from":"a.test","to":"*.b.test"}]}`, true, 1},
		{`{"abi":3}`, false, -1},
	} {
		var d Descriptor
		if err := json.Unmarshal([]byte(tc.descriptor), &d); err != nil {
			t.Fatal(err)
		}
		if d.Supported() != tc.valid {
			t.Errorf("descriptor support %s", tc.descriptor)
		}
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"redirects"`) != (tc.ruleCount >= 0) || len(d.Redirects) != max(tc.ruleCount, 0) {
			t.Errorf("presence changed: %s -> %s", tc.descriptor, raw)
		}
	}
	for _, input := range []string{`{"abi":2,"redirects":null}`, `{"abi":2,"redirects":[{"from":"a","to":"b","unexpected":true}]}`} {
		if json.Unmarshal([]byte(input), &Descriptor{}) == nil {
			t.Errorf("accepted invalid %s", input)
		}
	}
}
