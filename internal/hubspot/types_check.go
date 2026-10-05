package hubspot

import (
	"fmt"
	"sort"
	"strings"
)

// CheckTypes refuses association type ids that two pairs claim. Ids are
// global in HubSpot, so a configured id that is already a built-in one (or
// another pair's) would re-point that type and its labels.
func CheckTypes(cfg Config) error {
	owner := map[int]string{}
	var problems []string
	claim := func(id int, p string) {
		if id == 0 {
			return
		}
		if prev, ok := owner[id]; ok && prev != p {
			problems = append(problems, fmt.Sprintf("association type %d is %s and %s", id, prev, p))
			return
		}
		owner[id] = p
	}
	for _, t := range builtInTypes {
		claim(t.typeID, t.from+"→"+t.to+" (built in)")
		claim(t.inverseID, t.to+"→"+t.from+" (built in)")
	}
	keys := make([]string, 0, len(cfg.AssociationTypes))
	for k := range cfg.AssociationTypes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := cfg.AssociationTypes[k]
		from, to, _ := strings.Cut(k, "/")
		from, to = normalizeType(from), normalizeType(to)
		claim(v.DefaultTypeID, from+"→"+to)
		claim(v.InverseDefaultTypeID, to+"→"+from)
		for _, l := range v.Labels {
			claim(l.TypeID, from+"→"+to)
			claim(l.InverseTypeID, to+"→"+from)
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("hubspot.associationTypes: %s", strings.Join(problems, "; "))
	}
	return nil
}
