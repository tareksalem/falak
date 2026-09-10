package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	pb "github.com/tareksalem/falak/api/proto/v1alpha1pb"
	"github.com/tareksalem/falak/config"
	"github.com/tareksalem/falak/falak/internal"
)

// loadServiceSpec parses a YAML / JSON / pre-exported CUE file into a
// (name, ServiceSpec) pair via config.ServiceConfig + ToServiceSpec,
// then lowers the typed spec into the proto shape ready for the gRPC
// call. CUE files must be pre-exported with `cue export -o file.json`;
// raw CUE compilation deliberately stays in the daemon's loader.
func loadServiceSpec(path string) (string, *pb.ServiceSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", nil, fmt.Errorf("read %s: %w", path, err)
	}
	cfg := &config.ServiceConfig{}
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, ".yaml"), strings.HasSuffix(lower, ".yml"):
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return "", nil, fmt.Errorf("parse yaml: %w", err)
		}
	case strings.HasSuffix(lower, ".json"), strings.HasSuffix(lower, ".cue"):
		if err := json.Unmarshal(data, cfg); err != nil {
			return "", nil, fmt.Errorf("parse json/cue: %w", err)
		}
	default:
		return "", nil, fmt.Errorf("unsupported file extension on %s (expected .cue/.yaml/.yml/.json)", path)
	}
	if strings.TrimSpace(cfg.Name) == "" {
		return "", nil, fmt.Errorf("service definition missing required `name` field")
	}
	if _, err := cfg.ToServiceSpec(); err != nil {
		return "", nil, fmt.Errorf("convert spec: %w", err)
	}
	return cfg.Name, serviceConfigToProto(cfg), nil
}

// serviceConfigToProto lowers the declarative ServiceConfig into the
// gRPC wire shape, applying the same defaults the daemon-side converter
// applies. Kept in-process so the CLI doesn't need to call back to the
// daemon for a spec validation round-trip.
func serviceConfigToProto(cfg *config.ServiceConfig) *pb.ServiceSpec {
	out := &pb.ServiceSpec{
		Visibility: cfg.Visibility,
		Group:      cfg.Group,
	}
	if out.Visibility == "" {
		out.Visibility = "cluster"
	}
	for _, p := range cfg.Ports {
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		out.Ports = append(out.Ports, &pb.ServicePort{
			Name:     p.Name,
			Port:     uint32(p.Port),
			Protocol: proto,
		})
	}
	portNames := make([]string, 0, len(cfg.Ports))
	for _, p := range cfg.Ports {
		portNames = append(portNames, p.Name)
	}
	for _, b := range cfg.Backends {
		w := int32(b.Weight)
		if w == 0 {
			w = 100
		}
		pm := b.PortMap
		if len(pm) == 0 {
			pm = make(map[string]string, len(portNames))
			for _, n := range portNames {
				pm[n] = n
			}
		}
		out.Backends = append(out.Backends, &pb.ServiceBackend{
			Capsule: b.Capsule,
			PortMap: pm,
			Weight:  w,
		})
	}
	if cfg.Strategy != nil {
		out.Strategy = strategyConfigToProto(cfg.Strategy)
	}
	if cfg.Timeouts != nil {
		idle, _ := time.ParseDuration(cfg.Timeouts.Idle)
		conn, _ := time.ParseDuration(cfg.Timeouts.Connect)
		out.Timeouts = &pb.ServiceTimeouts{
			IdleMs:    idle.Milliseconds(),
			ConnectMs: conn.Milliseconds(),
		}
	}
	return out
}

// strategyConfigToProto lowers the Strategy block.
func strategyConfigToProto(s *config.StrategyConfig) *pb.Strategy {
	out := &pb.Strategy{Type: s.Type}
	if out.Type == "" {
		out.Type = "static"
	}
	if s.Canary != nil {
		interval, _ := time.ParseDuration(s.Canary.Interval)
		out.Canary = &pb.CanaryStrategy{
			Target:          s.Canary.Target,
			From:            s.Canary.From,
			Step:            int32(s.Canary.Step),
			IntervalMs:      interval.Milliseconds(),
			SuccessCriteria: append([]string(nil), s.Canary.SuccessCriteria...),
			AbortOn:         append([]string(nil), s.Canary.AbortOn...),
		}
	}
	if s.BlueGreen != nil {
		drain, _ := time.ParseDuration(s.BlueGreen.Drain)
		if drain <= 0 {
			drain = 30 * time.Second
		}
		out.BlueGreen = &pb.BlueGreenStrategy{
			Active:  s.BlueGreen.Active,
			DrainMs: drain.Milliseconds(),
		}
	}
	return out
}

// defaultDetailFormat returns the user-selected format, defaulting to
// YAML so nested strategy fields keep their structure.
func defaultDetailFormat(cmd *cobra.Command) internal.OutputFormat {
	raw, _ := cmd.Flags().GetString("output")
	if raw == "" {
		return internal.FormatYAML
	}
	return internal.ParseOutputFormat(raw)
}

// defaultListFormat returns the user-selected format, defaulting to
// table — the standard kubectl-style list view.
func defaultListFormat(cmd *cobra.Command) internal.OutputFormat {
	raw, _ := cmd.Flags().GetString("output")
	if raw == "" || raw == "table" {
		return internal.FormatTable
	}
	return internal.ParseOutputFormat(raw)
}

// printServiceDetail renders a single Service resource. Default
// detail output is YAML so nested strategy fields stay structured.
func printServiceDetail(s *pb.ServiceResource, format internal.OutputFormat) error {
	switch format {
	case internal.FormatJSON:
		return internal.PrintJSON(os.Stdout, s)
	case internal.FormatTable:
		t := internal.NewTable(os.Stdout, "NAME", "VISIBILITY", "STATUS", "BACKENDS", "PORTS")
		t.Row(
			s.Meta.GetName(),
			s.Spec.GetVisibility(),
			s.Status.GetStatus(),
			backendsSummary(s.Spec),
			portsSummary(s.Spec),
		)
		t.Flush()
		return nil
	default:
		return printYAML(os.Stdout, s)
	}
}

// printServiceList renders the list view. Default is the table view.
func printServiceList(resp *pb.ListServicesResponse, format internal.OutputFormat) error {
	switch format {
	case internal.FormatJSON:
		return internal.PrintJSON(os.Stdout, resp.Services)
	case internal.FormatYAML:
		return printYAML(os.Stdout, resp.Services)
	default:
		t := internal.NewTable(os.Stdout, "NAME", "VISIBILITY", "STATUS", "BACKENDS", "PORTS")
		for _, s := range resp.Services {
			t.Row(
				s.Meta.GetName(),
				s.Spec.GetVisibility(),
				s.Status.GetStatus(),
				backendsSummary(s.Spec),
				portsSummary(s.Spec),
			)
		}
		t.Flush()
		return nil
	}
}

// backendsSummary renders "v1=90,v2=10" for the table view.
func backendsSummary(spec *pb.ServiceSpec) string {
	if spec == nil {
		return ""
	}
	parts := make([]string, 0, len(spec.Backends))
	for _, b := range spec.Backends {
		parts = append(parts, fmt.Sprintf("%s=%d", b.Capsule, b.Weight))
	}
	return strings.Join(parts, ",")
}

// portsSummary renders "http:8080/tcp" for the table view.
func portsSummary(spec *pb.ServiceSpec) string {
	if spec == nil {
		return ""
	}
	parts := make([]string, 0, len(spec.Ports))
	for _, p := range spec.Ports {
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		parts = append(parts, fmt.Sprintf("%s:%d/%s", p.Name, p.Port, proto))
	}
	return strings.Join(parts, ",")
}

// printYAML wraps the shared YAML printer so service_cmds.go does not
// have to import gopkg.in/yaml.v3 directly.
func printYAML(w io.Writer, v interface{}) error {
	return internal.PrintYAML(w, v)
}

// runContext returns a context bounded to the given timeout. Centralised
// so each subcommand can stay terse.
func runContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), timeout)
}
