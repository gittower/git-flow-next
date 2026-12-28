package cmd

import (
	"strings"

	"github.com/gittower/git-flow-next/internal/git"
)

// qualifyTopicBranchName returns the full and short name of a topic branch of
// the type with the given prefix. The name may be given with or without the
// prefix: "feature/f3" and "f3" both resolve to "feature/f3". A name that
// already starts with the prefix is taken as fully qualified, as publish and
// track do, unless only the prefixed form of it exists. The result always
// carries the prefix, so a bare branch outside the type is never picked.
func qualifyTopicBranchName(repo *git.Repo, prefix, name string) (fullName, shortName string) {
	if prefix == "" {
		return name, name
	}
	if strings.HasPrefix(name, prefix) {
		if repo.BranchExists(name) != nil && repo.BranchExists(prefix+name) == nil {
			return prefix + name, name
		}
		return name, strings.TrimPrefix(name, prefix)
	}
	return prefix + name, name
}

// normalizeTopicBranchName returns the full and short name for a topic branch
// name that is not expected to exist yet, such as the target of a rename. A
// name that already starts with the prefix is taken as fully qualified.
func normalizeTopicBranchName(prefix, name string) (fullName, shortName string) {
	if prefix == "" {
		return name, name
	}
	if strings.HasPrefix(name, prefix) {
		return name, strings.TrimPrefix(name, prefix)
	}
	return prefix + name, name
}
