package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	Listen          string   `yaml:"listen"`
	PublicOrigin    string   `yaml:"public_origin"`
	DevOrigins      []string `yaml:"dev_origins"`
	TrustedProxyIPs []string `yaml:"trusted_proxy_ips"`
	// Identity header contract the proxy speaks: "gateway" (the default: the
	// X-Auth-* headers described in deployment/README.md) or "headers" (one
	// user header and one groups header, as sent by common forward-auth
	// proxies such as oauth2-proxy, Authelia or authentik).
	AuthMode string `yaml:"auth_mode"`
	// Exact X-Auth-Issuer that the gateway asserts for verified humans.
	// Required in gateway mode, refused in headers mode.
	Issuer string `yaml:"issuer"`
	// Headers mode only: the header carrying the signed-in user, the header
	// carrying their groups, the separator between groups (default ","), and
	// an optional display-name header used for audit logs only.
	UserHeader      string `yaml:"user_header"`
	GroupsHeader    string `yaml:"groups_header"`
	GroupsSeparator string `yaml:"groups_separator"`
	NameHeader      string `yaml:"name_header"`
	// Exact, case-sensitive identity provider group names. A human in any
	// listed group is admitted; an empty or missing list admits nobody.
	AllowedGroups []string `yaml:"allowed_groups"`
	// Optional defense in depth: the proxy overwrites X-Term-Relay-Proxy-Token.
	ProxyTokenFile string `yaml:"proxy_token_file"`
	DevNoAuth      bool   `yaml:"dev_no_auth"`
	SessionSocket  string `yaml:"session_socket"`
}

// LoadConfig reads one strict YAML document. Unknown keys are errors so that a
// misspelled or retired setting (such as allowed_users) cannot be ignored.
func LoadConfig(path string) (Config, error) {
	var cfg Config
	if strings.EqualFold(filepath.Ext(path), ".toml") {
		return cfg, fmt.Errorf("%s: TOML configuration is no longer supported; convert it to YAML with the same keys (see deployment/term-relay.example.yaml)", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	// The strict decoder alone decides which files load, exactly as before.
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("%s: configuration is empty", path)
		}
		// Its messages quote the supplied text (a scalar where a list
		// belongs, an unknown key), so a refusal is explained from the node
		// tree by setting name and line instead; startup errors never repeat
		// a value.
		return Config{}, fmt.Errorf("%s: invalid YAML configuration: %s", path, diagnose(data))
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("%s: configuration must be a single YAML document", path)
	}
	return cfg, nil
}

// diagnose explains a file the strict decoder refused without quoting it. It
// never decides validity: it only names the first problem it can locate.
func diagnose(data []byte) string {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return "not well-formed YAML"
	}
	if err := checkShape(&root); err != nil {
		return err.Error()
	}
	return "a setting has the wrong type"
}

// diagnoseBudget bounds the work the diagnosis does: merges can name one
// mapping through many aliases, so the pairs and list entries it would
// inspect are counted and the diagnosis stops with a generic message once the
// budget is spent. The strict decoder has already refused the file, so the
// error is reported either way; only the explanation is cut short.
const diagnoseBudget = 10000

var errDiagnoseLimit = errors.New("the configuration is too large to explain setting by setting")

// settingName matches every Config key; anything else is reported unnamed.
var settingName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// checkShape requires one mapping whose keys are Config settings and whose
// values have each setting's kind. It names a setting and a line, never text
// the file supplied: an unknown key is named only if it looks like a setting.
func checkShape(root *yaml.Node) error {
	doc := root
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
		doc = doc.Content[0]
	}
	if doc.Kind != yaml.MappingNode {
		return errors.New("the document must be a mapping of settings")
	}
	kinds := map[string]reflect.Kind{}
	types := map[string]reflect.Type{}
	t := reflect.TypeOf(Config{})
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		kinds[name] = t.Field(i).Type.Kind()
		types[name] = t.Field(i).Type
	}
	// A YAML merge key (<<) contributes the pairs of the mapping, or the
	// list of mappings, it names; check those pairs like any other, so a
	// valid merge is never what the diagnosis points at. Explicit keys
	// override merged ones, so merged pairs are not "set twice".
	type pair struct {
		key, value *yaml.Node
		merged     bool
	}
	var pairs []pair
	work := 0
	spend := func(n int) error {
		work += n
		if work > diagnoseBudget {
			return errDiagnoseLimit
		}
		return nil
	}
	for i := 0; i+1 < len(doc.Content); i += 2 {
		if err := spend(1); err != nil {
			return err
		}
		key, value := doc.Content[i], doc.Content[i+1]
		if key.Kind == yaml.ScalarNode && key.Tag == "!!merge" {
			sources := []*yaml.Node{resolveAlias(value)}
			if sources[0].Kind == yaml.SequenceNode {
				sources = sources[0].Content
			}
			for _, source := range sources {
				source = resolveAlias(source)
				if source.Kind != yaml.MappingNode {
					return fmt.Errorf("line %d: a merge (<<) must name a mapping of settings", key.Line)
				}
				// Every alias to the same mapping costs its full size.
				if err := spend(1 + len(source.Content)/2); err != nil {
					return err
				}
				for j := 0; j+1 < len(source.Content); j += 2 {
					pairs = append(pairs, pair{source.Content[j], source.Content[j+1], true})
				}
			}
			continue
		}
		pairs = append(pairs, pair{key, value, false})
	}
	// The strict decoder uses an explicit key over a merged one, and the
	// first merged mapping over later ones. Check only the pair that takes
	// effect, so an overridden default is never what a line number names.
	explicit := map[string]bool{}
	for _, p := range pairs {
		if !p.merged && p.key.Kind == yaml.ScalarNode {
			explicit[p.key.Value] = true
		}
	}
	mergedSeen := map[string]bool{}
	effective := pairs[:0:0]
	for _, p := range pairs {
		if p.merged && p.key.Kind == yaml.ScalarNode {
			if explicit[p.key.Value] || mergedSeen[p.key.Value] {
				continue
			}
			mergedSeen[p.key.Value] = true
		}
		effective = append(effective, p)
	}
	seen := map[string]bool{}
	for _, p := range effective {
		key, value := p.key, p.value
		kind, known := kinds[key.Value]
		if key.Kind != yaml.ScalarNode || !known {
			if key.Kind == yaml.ScalarNode && settingName.MatchString(key.Value) {
				return fmt.Errorf("line %d: unknown setting %s", key.Line, key.Value)
			}
			return fmt.Errorf("line %d: unknown setting", key.Line)
		}
		if !p.merged {
			if seen[key.Value] {
				return fmt.Errorf("line %d: %s is set twice", key.Line, key.Value)
			}
			seen[key.Value] = true
		}
		// An alias (*name) stands for its anchored node; check what it points
		// to, so an anchored list and its expanded copy load the same.
		value = resolveAlias(value)
		want, wantKind := yaml.ScalarNode, "a single value"
		if kind == reflect.Slice {
			want, wantKind = yaml.SequenceNode, "a list"
		}
		// A null (~, null or nothing) is a valid value for any setting: the
		// strict decoder leaves it unset.
		if value.Kind == yaml.ScalarNode && value.Tag == "!!null" {
			continue
		}
		if value.Kind != want {
			return fmt.Errorf("line %d: %s must be %s", key.Line, key.Value, wantKind)
		}
		if want == yaml.SequenceNode {
			// Decode below walks every entry; an aliased list is paid for at
			// each use.
			if err := spend(len(value.Content)); err != nil {
				return err
			}
			for _, item := range value.Content {
				if resolveAlias(item).Kind != yaml.ScalarNode {
					return fmt.Errorf("line %d: each %s entry must be a single value", item.Line, key.Value)
				}
			}
		}
		// The right shape can still hold a value of the wrong type (a
		// boolean that is not true or false): name that setting alone.
		if err := value.Decode(reflect.New(types[key.Value]).Interface()); err != nil {
			return fmt.Errorf("line %d: %s has a value of the wrong type", key.Line, key.Value)
		}
	}
	return nil
}

// resolveAlias follows a chain of aliases to the anchored node. yaml.v3 refuses
// alias cycles while parsing, but the walk is still bounded.
func resolveAlias(n *yaml.Node) *yaml.Node {
	for i := 0; i < 32 && n != nil && n.Kind == yaml.AliasNode && n.Alias != nil; i++ {
		n = n.Alias
	}
	return n
}
