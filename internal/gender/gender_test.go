package gender

import "testing"

func TestOf(t *testing.T) {
	for in, want := range map[string]string{
		"MALE": "male", "TransgenderMale": "transgender_male", "TRANSGENDER_FEMALE": "transgender_female",
		"non-binary": "non_binary", "Non Binary": "non_binary", "": Unknown, "other": Unknown, "Unknown": Unknown,
	} {
		if got := Of(in); got != want {
			t.Errorf("Of(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFilter(t *testing.T) {
	for _, c := range []struct {
		only, not []string
		yes, no   []string
		says      string
	}{
		{nil, nil, []string{"MALE", "FEMALE", ""}, nil, ""},
		{[]string{"female"}, nil, []string{"FEMALE", "Female"}, []string{"MALE", "TRANSGENDER_FEMALE", ""}, "only female"},
		{[]string{"Male"}, nil, []string{"MALE"}, []string{"FEMALE", "TRANSGENDER_MALE"}, "only male"},
		{nil, []string{"transgender-male"}, []string{"MALE", "FEMALE", "TransgenderFemale", ""}, []string{"TransgenderMale"}, "not transgender_male"},
		// A whole list of whom to take says it all.
		{[]string{"male"}, []string{"male"}, []string{"MALE"}, []string{"FEMALE"}, "only male"},
		{[]string{"all"}, []string{"male"}, []string{"MALE", ""}, nil, ""},
		{nil, []string{"unknown", " "}, []string{"MALE"}, []string{"", "other"}, "not unknown"},
	} {
		f, err := Parse(c.only, c.not)
		if err != nil {
			t.Fatalf("Parse(%v, %v): %v", c.only, c.not, err)
		}
		for _, g := range c.yes {
			if !f.Allows(g) {
				t.Errorf("%v/%v leaves out %q", c.only, c.not, g)
			}
		}
		for _, g := range c.no {
			if f.Allows(g) {
				t.Errorf("%v/%v allows %q", c.only, c.not, g)
			}
		}
		if f.String() != c.says {
			t.Errorf("%v/%v says %q, want %q", c.only, c.not, f.String(), c.says)
		}
	}
	for _, bad := range [][2][]string{{{"woman"}, nil}, {nil, {"mail"}}, {nil, {"all"}}} {
		if _, err := Parse(bad[0], bad[1]); err == nil {
			t.Errorf("Parse(%v, %v) is accepted", bad[0], bad[1])
		}
	}
}
