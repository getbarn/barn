package catalog

import "slices"

// Releases returns the releases of the Plugin name that target apiVersion,
// the Plugin API version this Barn speaks, newest first. It is empty if
// the Catalog doesn't list the Plugin.
func (c *Catalog) Releases(name string, apiVersion int) []Release {
	return c.ReleasesInRange(name, apiVersion, apiVersion)
}

// ReleasesInRange returns the releases of the Plugin name whose target Plugin
// API version is between minAPI and maxAPI inclusive, newest version first
// (breaking version ties by higher API version). It is empty if the Catalog
// doesn't list the Plugin.
func (c *Catalog) ReleasesInRange(name string, minAPI, maxAPI int) []Release {
	var releases []Release
	for _, p := range c.Plugins {
		if p.Name != name {
			continue
		}
		for _, r := range p.Releases {
			if r.APIVersion >= minAPI && r.APIVersion <= maxAPI {
				releases = append(releases, r)
			}
		}
	}
	slices.SortStableFunc(releases, func(a, b Release) int {
		if cmp := compareVersions(b.Version, a.Version); cmp != 0 {
			return cmp
		}
		return b.APIVersion - a.APIVersion
	})
	return releases
}

// CompareVersions compares two release versions, such as "1.2.0" and
// "1.10.0", as the Catalog orders them: -1 if a is older, 1 if newer, 0 if
// the same. A version that doesn't parse sorts as 0.
func CompareVersions(a, b string) int {
	return compareVersions(a, b)
}
