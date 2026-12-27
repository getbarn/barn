package plugin

import (
	"encoding/json"
	"fmt"

	"github.com/getbarn/barn/internal/config"
	"github.com/getbarn/barn/internal/detect"
	"github.com/getbarn/barn/internal/engine"
	"github.com/getbarn/barn/internal/recipe"
)

// IntegrationDecl is an Integration a Plugin adds: its name and the
// detection rule a Project using it matches. Its module answers
// sdk.CallIntegration for the name with the layer the Integration adds.
type IntegrationDecl struct {
	Name   string      `json:"name"`
	Detect detect.Rule `json:"detect"`
}

// validateIntegrations checks the Integrations a manifest declares.
func validateIntegrations(integrations []IntegrationDecl) error {
	if err := checkNames("integrations", "Integration", integrations, func(in IntegrationDecl) string { return in.Name }); err != nil {
		return err
	}
	for i, in := range integrations {
		if err := in.Detect.Validate(); err != nil {
			return fmt.Errorf("integrations[%d] (%s): %w", i, in.Name, err)
		}
	}
	return nil
}

// integrationsTaken fails when p adds an Integration of a name another
// installed Plugin's Integrations have, since the Recipe Resolver and `barn
// info` know Integrations by name.
func (h *Host) integrationsTaken(p Plugin) error {
	taken := map[string]string{} // Integration name → who has it
	h.mu.RLock()
	for _, other := range h.plugins {
		if other.Name == p.Name {
			continue // adding p replaces it
		}
		for _, in := range other.Integrations {
			taken[in.Name] = "Plugin " + other.Name
		}
	}
	h.mu.RUnlock()
	for _, in := range p.Integrations {
		if who, ok := taken[in.Name]; ok {
			return fmt.Errorf("Plugin %s adds Integration %s, but %s already has an Integration of that name", p.Name, in.Name, who)
		}
	}
	return nil
}

// Integrations are every Integration that may detect a Project: the
// installed Plugins'. The Recipe Resolver applies the detected ones by name,
// whichever Plugin adds them.
func (h *Host) Integrations() []recipe.Integration {
	return h.integrations(h.knownEngines(), nil)
}

// integrations are Integrations, whose layers' Services may name engines.
func (h *Host) integrations(engines engine.Known, reads map[string]fileState) []recipe.Integration {
	var integrations []recipe.Integration
	for _, p := range h.List() {
		for _, in := range p.Integrations {
			integrations = append(integrations, pluginIntegration{host: h, plugin: p, decl: in, engines: engines, reads: reads})
		}
	}
	return integrations
}

// pluginIntegration is an Integration a Plugin adds, as the Recipe Resolver
// sees it: detected by the rule its manifest declares, its layer from its
// module.
type pluginIntegration struct {
	host   *Host
	plugin Plugin
	decl   IntegrationDecl
	// engines are the Engines its layer's Services may name.
	engines engine.Known
	// reads, if non-nil, collects file dependencies observed during Defaults.
	reads map[string]fileState
}

// integrationResponse is a module's answer to an Integration call (see
// sdk.IntegrationResult).
type integrationResponse struct {
	Error string `json:"error"`
	// Layer is keyed like barn.toml.
	Layer    json.RawMessage `json:"layer"`
	Warnings []string        `json:"warnings"`
}

func (r *integrationResponse) responseErr() string { return r.Error }

func (in pluginIntegration) Name() string           { return in.decl.Name }
func (in pluginIntegration) Detection() detect.Rule { return in.decl.Detect }

// source names the Integration, and so its Plugin, in errors and warnings,
// such as the Resolver's error when two Integrations set the same key.
func (in pluginIntegration) source() string {
	return fmt.Sprintf("the %s Integration (Plugin %s)", in.decl.Name, in.plugin.Name)
}

func (in pluginIntegration) Defaults(dir string) (config.Layer, error) {
	var res integrationResponse
	if err := in.host.callTracked(in.plugin, in.source(), request{Call: callIntegration, Name: in.decl.Name}, dir, &res, in.reads); err != nil {
		return config.Layer{}, err
	}
	l, err := parseLayer(in.source(), res.Layer, in.engines)
	if err != nil {
		return config.Layer{}, err
	}
	for _, w := range res.Warnings {
		l.Warnings = append(l.Warnings, in.source()+": "+w)
	}
	return l, nil
}
