package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"
	"cuelang.org/go/cue/errors"
	"cuelang.org/go/cue/load"
	"gopkg.in/yaml.v3"

	pb "github.com/tareksalem/falak/api/proto/v1alpha1pb"
	"github.com/tareksalem/falak/config"
)

// loadCapsuleSpec reads a CUE / YAML / JSON file describing a single
// capsule and lowers it into a CreateCapsuleRequest proto ready for the
// gRPC call. CUE files are compiled in-process (same library the daemon
// uses for --config), so the operator does not need a separate
// `cue export` step.
//
// Limits in scope today: name, image, orbit, tier, labels, command,
// replicas, runtime.env, runtime.network.{mode,ports}. Advanced fields
// (placement, scaling, momentum, registry, snapshot, group) are not
// carried through the gRPC API yet — declare them under the daemon's
// `capsules:` config block instead. The loader rejects any group-kind
// capsule explicitly.
func loadCapsuleSpec(path, cluster string) (*pb.CreateCapsuleRequest, error) {
	cfg, err := decodeCapsuleConfig(path)
	if err != nil {
		return nil, err
	}
	if cfg.Kind != "" && cfg.Kind != "capsule" {
		return nil, fmt.Errorf("kind %q not supported by capsule create (groups must be declared in the daemon config)", cfg.Kind)
	}
	if strings.TrimSpace(cfg.Name) == "" {
		return nil, fmt.Errorf("capsule definition missing required `name` field")
	}
	if strings.TrimSpace(cfg.Image) == "" {
		return nil, fmt.Errorf("capsule definition missing required `image` field")
	}
	if strings.TrimSpace(cfg.Orbit) == "" {
		return nil, fmt.Errorf("capsule definition missing required `orbit` field")
	}
	if err := rejectUnsupportedCapsuleFields(cfg); err != nil {
		return nil, err
	}
	return capsuleConfigToProto(cluster, cfg), nil
}

// decodeCapsuleConfig dispatches by extension: .cue compiles via the CUE
// runtime, .yaml/.yml goes through gopkg.in/yaml.v3, .json through
// encoding/json. The CUE path supports the same `capsule: {…}` envelope
// the README + docs/SELF_TESTING.md show.
func decodeCapsuleConfig(path string) (*config.CapsuleConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, ".cue"):
		return decodeCapsuleCUE(data, path)
	case strings.HasSuffix(lower, ".yaml"), strings.HasSuffix(lower, ".yml"):
		var wrap struct {
			Capsule *config.CapsuleConfig `yaml:"capsule"`
		}
		if err := yaml.Unmarshal(data, &wrap); err != nil {
			return nil, fmt.Errorf("parse yaml: %w", err)
		}
		if wrap.Capsule == nil {
			// Allow bare top-level form as well.
			cfg := &config.CapsuleConfig{}
			if err := yaml.Unmarshal(data, cfg); err != nil {
				return nil, fmt.Errorf("parse yaml: %w", err)
			}
			return cfg, nil
		}
		return wrap.Capsule, nil
	case strings.HasSuffix(lower, ".json"):
		var wrap struct {
			Capsule *config.CapsuleConfig `json:"capsule"`
		}
		if err := json.Unmarshal(data, &wrap); err != nil {
			return nil, fmt.Errorf("parse json: %w", err)
		}
		if wrap.Capsule == nil {
			cfg := &config.CapsuleConfig{}
			if err := json.Unmarshal(data, cfg); err != nil {
				return nil, fmt.Errorf("parse json: %w", err)
			}
			return cfg, nil
		}
		return wrap.Capsule, nil
	default:
		return nil, fmt.Errorf("unsupported file extension on %s (expected .cue/.yaml/.yml/.json)", path)
	}
}

// decodeCapsuleCUE compiles a CUE file containing a `capsule: { … }`
// block and decodes the body into config.CapsuleConfig. Uses cue/load
// so imports of the repo's own schema (`#Capsule` and friends from
// the `github.com/tareksalem/falak/cue` package) resolve via the
// repo's cue.mod/module.cue.
func decodeCapsuleCUE(data []byte, path string) (*config.CapsuleConfig, error) {
	v, err := compileCUEFile(path, data)
	if err != nil {
		return nil, err
	}
	body := v.LookupPath(cueCapsulePath())
	if !body.Exists() {
		// Fall back to top-level form: the whole document IS the capsule.
		body = v
	}
	cfg := &config.CapsuleConfig{}
	if err := body.Decode(cfg); err != nil {
		return nil, fmt.Errorf("decode capsule from cue: %w", err)
	}
	return cfg, nil
}

// compileCUEFile compiles a single CUE file with full module-aware
// import resolution. Falls back to cuecontext.CompileBytes when the
// file is outside a CUE module (no cue.mod found up the tree) or when
// the instance build fails — keeps the ad-hoc-file-in-/tmp path simple.
func compileCUEFile(path string, data []byte) (cue.Value, error) {
	ctx := cuecontext.New()

	// Honour cue.mod/module.cue: load the file as an instance, which
	// makes imports resolve against the surrounding module. cue/load
	// walks upward from `Dir` to find cue.mod.
	abs, absErr := filepath.Abs(path)
	if absErr == nil {
		dir := filepath.Dir(abs)
		insts := load.Instances([]string{abs}, &load.Config{Dir: dir})
		if len(insts) > 0 && insts[0] != nil && insts[0].Err == nil {
			v := ctx.BuildInstance(insts[0])
			if err := v.Err(); err == nil {
				return v, nil
			}
			// fall through to the simple compiler on error so the
			// caller sees a sharper diagnostic from the raw bytes.
		}
	}

	v := ctx.CompileBytes(data)
	if e := v.Err(); e != nil {
		return v, fmt.Errorf("compile cue %s: %s", path, errors.Details(e, nil))
	}
	return v, nil
}

// rejectUnsupportedCapsuleFields fails fast when the file declares
// advanced fields the gRPC API can't carry today. Keeps users from
// silently losing config they thought was applied.
func rejectUnsupportedCapsuleFields(cfg *config.CapsuleConfig) error {
	if cfg.Group != nil {
		return fmt.Errorf("group capsules cannot be deployed through the API yet — use the daemon `capsules:` config block")
	}
	if cfg.Scaling != nil && len(cfg.Scaling.Rules) > 0 {
		return fmt.Errorf("scaling rules are not yet carried by the API — declare under the daemon `capsules:` config block")
	}
	if len(cfg.Placement) > 0 {
		return fmt.Errorf("placement rules are not yet carried by the API — declare under the daemon `capsules:` config block")
	}
	if cfg.Advanced != nil {
		return fmt.Errorf("advanced.momentum is not yet carried by the API — declare under the daemon `capsules:` config block")
	}
	if cfg.Runtime != nil {
		if cfg.Runtime.HealthCheck != nil {
			return fmt.Errorf("runtime.health_check is not yet carried by the API — declare under the daemon `capsules:` config block")
		}
		if cfg.Runtime.Registry != nil {
			return fmt.Errorf("runtime.registry credentials are not yet carried by the API — declare under the daemon `capsules:` config block")
		}
		if cfg.Runtime.Snapshot != nil {
			return fmt.Errorf("runtime.snapshot config is not yet carried by the API — declare under the daemon `capsules:` config block")
		}
		if cfg.Runtime.FailurePolicy != nil {
			return fmt.Errorf("runtime.failure_policy is not yet carried by the API — declare under the daemon `capsules:` config block")
		}
		if cfg.Runtime.LogRetention != nil {
			return fmt.Errorf("runtime.log_retention is not yet carried by the API — declare under the daemon `capsules:` config block")
		}
		if cfg.Runtime.StatsInterval != "" {
			return fmt.Errorf("runtime.stats_interval is not yet carried by the API — declare under the daemon `capsules:` config block")
		}
	}
	if cfg.Resources != nil && (cfg.Resources.Memory != "" || cfg.Resources.MemoryMax != "" || cfg.Resources.Disk != "") {
		// Memory/disk arrive as human strings ("512MB"); the API request
		// uses int64 MB. Parsing belongs in the daemon side; for now
		// only CPU count + the int forms flow through.
		return fmt.Errorf("resources.memory / resources.memory_max / resources.disk strings are not yet carried by the API — declare numeric MB values or use the daemon `capsules:` config block")
	}
	return nil
}

// capsuleConfigToProto lowers the declarative CapsuleConfig into the
// gRPC wire shape. Fields rejectUnsupportedCapsuleFields excluded are
// not read here.
func capsuleConfigToProto(cluster string, c *config.CapsuleConfig) *pb.CreateCapsuleRequest {
	req := &pb.CreateCapsuleRequest{
		Cluster:     cluster,
		Name:        c.Name,
		Image:       c.Image,
		ImageDigest: c.ImageDigest,
		Orbit:       c.Orbit,
		Tier:        c.Tier,
		Labels:      c.Labels,
		Command:     c.Command,
	}
	if c.Resources != nil {
		req.CpuCores = int32(c.Resources.CPU)
		req.CpuCoresMax = int32(c.Resources.CPUMax)
	}
	if c.Replicas != nil {
		req.ReplicasMin = int32(c.Replicas.Min)
		req.ReplicasMax = int32(c.Replicas.Max)
		req.ReplicasExact = int32(c.Replicas.Exact)
	}
	if c.Runtime != nil {
		req.Env = c.Runtime.Env
		if c.Runtime.Network != nil {
			req.NetworkMode = c.Runtime.Network.Mode
			for _, p := range c.Runtime.Network.Ports {
				proto := p.Protocol
				if proto == "" {
					proto = "tcp"
				}
				req.Ports = append(req.Ports, &pb.PortMapping{
					Name:      p.Name,
					Container: int32(p.Container),
					Host:      int32(p.Host),
					Protocol:  proto,
				})
			}
		}
	}
	return req
}
