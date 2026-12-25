package config

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"
	_ "time/tzdata" // so that the zone does not depend on the image

	"gopkg.in/yaml.v3"
)

// Modes a key of the key-budgets block can have.
const (
	KeyBudgetModeFree    = "free"
	KeyBudgetModeLimited = "limited"
	KeyBudgetModeNitro   = "nitro"
	KeyBudgetModeSpare   = "spare"
	KeyBudgetModeControl = "control"
)

// Values of key-budgets.enforce.
const (
	KeyBudgetEnforceWhenReady = "when-ready"
	KeyBudgetEnforceOn        = "on"
	KeyBudgetEnforceOff       = "off"
)

const (
	keyBudgetsSection = "key-budgets"

	DefaultKeyBudgetTimezone  = "America/New_York"
	DefaultKeyBudgetNamesFile = "/run/gateway/key-names.json"
)

// KeyBudgetsConfig is the key-budgets block. Decoding it never fails the config
// around it: a block that is wrong carries its reason in Problem, and Validate
// returns it.
type KeyBudgetsConfig struct {
	// Enforce is when-ready (default), on or off.
	Enforce string `yaml:"enforce"`
	// Timezone sets where a day begins. Default: America/New_York.
	Timezone string `yaml:"timezone"`
	// NamesFile maps the hash of each client key to its name.
	NamesFile string `yaml:"names-file"`
	// HoldMargin multiplies what a guarantee is expected to need.
	HoldMargin float64 `yaml:"hold-margin"`
	// CushionPercent is kept free on every login.
	CushionPercent float64 `yaml:"cushion-percent"`
	// CacheReadWeight is how much of a cache read's price counts.
	CacheReadWeight float64 `yaml:"cache-read-weight"`
	// BurstHours caps a pot, in hours of its pace.
	BurstHours  float64              `yaml:"burst-hours"`
	Spare       KeyBudgetSpare       `yaml:"spare"`
	Nitro       KeyBudgetNitro       `yaml:"nitro"`
	AgentLimits KeyBudgetAgentLimits `yaml:"agent-limits"`
	// Prices override the list prices in the binary, by upstream model ID.
	Prices map[string]ModelPrice `yaml:"prices"`
	// Keys are ranked: the first one is served before any other.
	Keys []KeyBudgetKey `yaml:"keys"`

	// Problem says why the block can't be used, without any of its values. Empty
	// when it can.
	Problem string `yaml:"-"`
	// Raw is the block as written, so that saving the config never rewrites it.
	Raw yaml.Node `yaml:"-"`
}

// KeyBudgetSpare says when spare capacity opens and closes, in hours of pace.
type KeyBudgetSpare struct {
	OpenHours float64 `yaml:"open-hours"`
	KeepHours float64 `yaml:"keep-hours"`
}

// KeyBudgetNitro bounds the logins a nitro key may drain.
type KeyBudgetNitro struct {
	MinHoursToReset float64 `yaml:"min-hours-to-reset"`
}

// KeyBudgetAgentLimits bounds what a control key may change by itself.
type KeyBudgetAgentLimits struct {
	MaxHours          float64 `yaml:"max-hours"`
	ExtraUSDPerDay    float64 `yaml:"extra-usd-per-day"`
	RedemptionsPerDay int     `yaml:"redemptions-per-day"`
}

// ModelPrice overrides a model's API list price, in dollars per million tokens. A
// rate given here counts at every prompt size, one left out stays the list's.
type ModelPrice struct {
	Input        *float64 `yaml:"input"`
	Output       *float64 `yaml:"output"`
	CacheRead    *float64 `yaml:"cache-read"`
	CacheWrite5m *float64 `yaml:"cache-write-5m"`
	CacheWrite1h *float64 `yaml:"cache-write-1h"`
	// WebSearch is dollars per search.
	WebSearch *float64 `yaml:"web-search"`
}

// KeyBudgetKey is one named client key.
type KeyBudgetKey struct {
	Name string `yaml:"name"`
	// Mode is free, limited, nitro, spare or control.
	Mode string `yaml:"mode"`
	// Guarantee is what the key can always use, by provider.
	Guarantee map[string]KeyBudgetGuarantee `yaml:"guarantee"`
	// SubagentsAs names the key that calls of sub-agents inside a turn count on.
	// It must be another listed key, itself without one.
	SubagentsAs string `yaml:"subagents-as"`
}

// KeyBudgetGuarantee is dollars at API list price.
type KeyBudgetGuarantee struct {
	USDPerDay  float64 `yaml:"usd-per-day"`
	USDPerWeek float64 `yaml:"usd-per-week"`
}

// DefaultKeyBudgetsConfig returns the settings of a block that names none.
func DefaultKeyBudgetsConfig() KeyBudgetsConfig {
	return KeyBudgetsConfig{
		Enforce:         KeyBudgetEnforceWhenReady,
		Timezone:        DefaultKeyBudgetTimezone,
		NamesFile:       DefaultKeyBudgetNamesFile,
		HoldMargin:      1.5,
		CushionPercent:  2,
		CacheReadWeight: 1,
		BurstHours:      12,
		Spare:           KeyBudgetSpare{OpenHours: 3, KeepHours: 2},
		Nitro:           KeyBudgetNitro{MinHoursToReset: 48},
		AgentLimits:     KeyBudgetAgentLimits{MaxHours: 12, ExtraUSDPerDay: 300, RedemptionsPerDay: 1},
	}
}

// UnmarshalYAML never returns an error, since one would fail the whole config.
func (c *KeyBudgetsConfig) UnmarshalYAML(node *yaml.Node) error {
	node = expandConfigAliases(node)
	decoded := DefaultKeyBudgetsConfig()
	decoded.Raw = *node

	type plain KeyBudgetsConfig
	err := checkKeyBudgetNode(node, reflect.TypeFor[plain](), keyBudgetsSection)
	if err == nil && node.Decode((*plain)(&decoded)) != nil {
		err = errors.New("key-budgets can't be read")
	}
	if err == nil {
		err = decoded.Validate()
	}
	if err != nil {
		decoded.Problem = err.Error()
	}
	*c = decoded
	return nil
}

// MarshalYAML returns the block as it was written, a wrong one included.
func (c KeyBudgetsConfig) MarshalYAML() (any, error) {
	if c.Raw.Kind != 0 {
		return deepCopyNode(&c.Raw), nil
	}
	type plain KeyBudgetsConfig
	return plain(c), nil
}

// SameSettings reports whether both blocks mean the same, however they are
// written.
func (c *KeyBudgetsConfig) SameSettings(other *KeyBudgetsConfig) bool {
	if c == nil || other == nil {
		return c == other
	}
	a, b := *c, *other
	a.Raw, b.Raw = yaml.Node{}, yaml.Node{}
	return reflect.DeepEqual(a, b)
}

// Validate returns why the block can't be used. The reason names the setting and
// never its value: it is logged and shown.
func (c *KeyBudgetsConfig) Validate() error {
	if c == nil {
		return nil
	}
	if c.Problem != "" {
		return errors.New(c.Problem)
	}
	switch c.Enforce {
	case KeyBudgetEnforceWhenReady, KeyBudgetEnforceOn, KeyBudgetEnforceOff:
	default:
		return errors.New("key-budgets.enforce must be when-ready, on or off")
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil || c.Timezone == "" {
		return errors.New("key-budgets.timezone is not a known time zone")
	}
	if strings.TrimSpace(c.NamesFile) == "" {
		return errors.New("key-budgets.names-file is empty")
	}
	for _, number := range []struct {
		name     string
		value    float64
		min, max float64
	}{
		{"hold-margin", c.HoldMargin, 1, math.MaxFloat64},
		{"cushion-percent", c.CushionPercent, 0, 100},
		{"cache-read-weight", c.CacheReadWeight, 0, 1},
		{"burst-hours", c.BurstHours, 0, math.MaxFloat64},
		{"spare.open-hours", c.Spare.OpenHours, 0, math.MaxFloat64},
		{"spare.keep-hours", c.Spare.KeepHours, 0, c.Spare.OpenHours},
		{"nitro.min-hours-to-reset", c.Nitro.MinHoursToReset, 0, math.MaxFloat64},
		{"agent-limits.max-hours", c.AgentLimits.MaxHours, 0, math.MaxFloat64},
		{"agent-limits.extra-usd-per-day", c.AgentLimits.ExtraUSDPerDay, 0, math.MaxFloat64},
		{"agent-limits.redemptions-per-day", float64(c.AgentLimits.RedemptionsPerDay), 0, math.MaxFloat64},
	} {
		// Written so that NaN fails too.
		if !(number.value >= number.min && number.value <= number.max) {
			return fmt.Errorf("key-budgets.%s is out of range", number.name)
		}
	}
	for _, price := range c.Prices {
		for _, rate := range []*float64{price.Input, price.Output, price.CacheRead, price.CacheWrite5m, price.CacheWrite1h, price.WebSearch} {
			if rate != nil && !validUSD(*rate) {
				return errors.New("key-budgets.prices has a rate that is out of range")
			}
		}
	}
	return c.validateKeys()
}

func (c *KeyBudgetsConfig) validateKeys() error {
	byName := make(map[string]KeyBudgetKey, len(c.Keys))
	for i, key := range c.Keys {
		at := fmt.Sprintf("key-budgets.keys[%d]", i)
		if key.Name == "" || key.Name != strings.TrimSpace(key.Name) {
			return fmt.Errorf("%s needs a name without spaces around it", at)
		}
		if _, ok := byName[key.Name]; ok {
			return fmt.Errorf("%s has the name of an earlier key", at)
		}
		byName[key.Name] = key
		switch key.Mode {
		case KeyBudgetModeFree, KeyBudgetModeLimited, KeyBudgetModeNitro, KeyBudgetModeSpare, KeyBudgetModeControl:
		default:
			return fmt.Errorf("%s.mode must be free, limited, nitro, spare or control", at)
		}
		// So that no later edit can throttle the most important key by mistake.
		if i == 0 && key.Mode != KeyBudgetModeFree && key.Mode != KeyBudgetModeNitro {
			return errors.New("the first key of key-budgets must be free or nitro")
		}
		for provider, guarantee := range key.Guarantee {
			if strings.TrimSpace(provider) == "" || !validUSD(guarantee.USDPerDay) || !validUSD(guarantee.USDPerWeek) {
				return fmt.Errorf("%s.guarantee is out of range", at)
			}
		}
	}
	for i, key := range c.Keys {
		if key.SubagentsAs == "" {
			continue
		}
		target, ok := byName[key.SubagentsAs]
		// A control key is refused everywhere, and so would be the sub-agents.
		if !ok || key.SubagentsAs == key.Name || target.SubagentsAs != "" || target.Mode == KeyBudgetModeControl {
			return fmt.Errorf("key-budgets.keys[%d].subagents-as must name another listed key that makes calls and has none itself", i)
		}
	}
	return nil
}

func validUSD(value float64) bool {
	return value >= 0 && value <= math.MaxFloat64
}

// checkKeyBudgetNode finds the first setting that is unknown, repeated or of the
// wrong kind. yaml.v3's own errors quote the value, and its strict mode needs the
// text, so neither can say where a problem is and keep the value out of it.
func checkKeyBudgetNode(node *yaml.Node, typ reflect.Type, path string) error {
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if node.Kind == yaml.ScalarNode && node.ShortTag() == "!!null" {
		return nil // left blank: the default stays
	}
	wrong := func(want string) error {
		return fmt.Errorf("%s must be %s (line %d)", path, want, node.Line)
	}
	switch typ.Kind() {
	case reflect.Struct, reflect.Map:
		if node.Kind != yaml.MappingNode {
			return wrong("a block of settings")
		}
		seen := make(map[string]bool, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if key.Kind != yaml.ScalarNode || seen[key.Value] {
				return fmt.Errorf("%s has a setting twice (line %d)", path, key.Line)
			}
			seen[key.Value] = true
			next, childPath := typ, path+"."+key.Value
			if typ.Kind() == reflect.Map {
				next, childPath = typ.Elem(), path+".*"
			} else if next = keyBudgetFieldType(typ, key.Value); next == nil {
				return fmt.Errorf("%s has an unknown setting (line %d)", path, key.Line)
			}
			if err := checkKeyBudgetNode(value, next, childPath); err != nil {
				return err
			}
		}
	case reflect.Slice:
		if node.Kind != yaml.SequenceNode {
			return wrong("a list")
		}
		for i, child := range node.Content {
			if err := checkKeyBudgetNode(child, typ.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	default:
		if node.Kind != yaml.ScalarNode || node.Decode(reflect.New(typ).Interface()) != nil {
			if typ.Kind() == reflect.String {
				return wrong("text")
			}
			return wrong("a number")
		}
	}
	return nil
}

func keyBudgetFieldType(typ reflect.Type, name string) reflect.Type {
	for field := range typ.Fields() {
		if tag := field.Tag.Get("yaml"); tag == name && tag != "-" {
			return field.Type
		}
	}
	return nil
}

// keyBudgetNodes returns the nodes of the document's key-budgets block. A setting
// that is there twice must not stop the config from loading, as it does elsewhere:
// checkKeyBudgetNode finds it and turns the budgets off.
func keyBudgetNodes(root *yaml.Node) map[*yaml.Node]bool {
	nodes := make(map[*yaml.Node]bool)
	var add func(*yaml.Node)
	add = func(node *yaml.Node) {
		nodes[node] = true
		for _, child := range node.Content {
			add(child)
		}
	}
	if block := keyBudgetsBlock(root); block != nil {
		add(*block)
	}
	return nodes
}

// withoutKeyBudgets returns the document with the block blanked.
func withoutKeyBudgets(root *yaml.Node) *yaml.Node {
	if keyBudgetsBlock(root) == nil {
		return root
	}
	root = deepCopyNode(root)
	*keyBudgetsBlock(root) = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
	return root
}

func keyBudgetsBlock(root *yaml.Node) **yaml.Node {
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == keyBudgetsSection {
			return &root.Content[i+1]
		}
	}
	return nil
}
