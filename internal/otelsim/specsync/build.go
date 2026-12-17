package specsync

import (
	"fmt"

	"clickcannon/internal/otelsim/catalog"
)

// Build parses the fetched inputs into a catalog of source groups (units are
// built later, by the catalog package, from the unit map).
func Build(in *Inputs) (*catalog.Catalog, error) {
	lock := catalog.Lock{}
	var groups []*catalog.Group

	sem, err := parseRegistry("semconv", in.Semconv)
	if err != nil {
		return nil, fmt.Errorf("semantic-conventions %s: %w", in.Semconv.Version, err)
	}
	groups = append(groups, sem...)
	lock.Sources = append(lock.Sources, lockSource("semconv", in.Semconv))

	if in.GenAI != nil {
		gen, err := parseRegistry("genai", *in.GenAI)
		if err != nil {
			return nil, fmt.Errorf("semantic-conventions-genai %s: %w", in.GenAI.Version, err)
		}
		groups = append(groups, gen...)
		lock.Sources = append(lock.Sources, lockSource("genai", *in.GenAI))
	}

	rec, err := parseReceivers(in.Contrib)
	if err != nil {
		return nil, fmt.Errorf("collector-contrib %s: %w", in.Contrib.Version, err)
	}
	groups = append(groups, rec...)
	lock.Sources = append(lock.Sources, lockSource("collector-contrib", in.Contrib))

	return catalog.NewFromGroups(lock, groups)
}

func lockSource(name string, f Fetched) catalog.LockSource {
	return catalog.LockSource{Name: name, Repo: f.Repo, Version: f.Version, URL: f.URL, SHA256: f.SHA256}
}
