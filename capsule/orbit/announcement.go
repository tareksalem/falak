package orbit

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tareksalem/falak/capsule"
	capsulePb "github.com/tareksalem/falak/capsule/proto/capsulepb"
)

// Signer signs orbit message content with the local node's private key.
// The content is the canonical byte sequence of (type + payload + senderID + timestamp).
type Signer interface {
	Sign(content []byte) ([]byte, error)
}

// Verifier verifies that a signature over the canonical content matches
// the public key associated with senderID.
type Verifier interface {
	Verify(senderID string, content []byte, signature []byte) bool
}

// Announcer publishes capsule announcements, status updates, and withdrawals to orbit topics.
type Announcer struct {
	manager  *Manager
	dedup    *Deduplicator
	nodeID   string
	signer   Signer
	verifier Verifier
	logger   *zap.Logger
}

// AnnouncerOption configures an Announcer.
type AnnouncerOption func(*Announcer)

// WithAnnouncerLogger sets the logger.
func WithAnnouncerLogger(logger *zap.Logger) AnnouncerOption {
	return func(a *Announcer) {
		a.logger = logger
	}
}

// WithAnnouncerNodeID sets the local node ID.
func WithAnnouncerNodeID(id string) AnnouncerOption {
	return func(a *Announcer) {
		a.nodeID = id
	}
}

// WithAnnouncerDedup sets the deduplicator.
func WithAnnouncerDedup(d *Deduplicator) AnnouncerOption {
	return func(a *Announcer) {
		a.dedup = d
	}
}

// WithAnnouncerSigner sets the signer for outgoing messages.
func WithAnnouncerSigner(s Signer) AnnouncerOption {
	return func(a *Announcer) {
		a.signer = s
	}
}

// WithAnnouncerVerifier sets the verifier for incoming messages.
func WithAnnouncerVerifier(v Verifier) AnnouncerOption {
	return func(a *Announcer) {
		a.verifier = v
	}
}

// NewAnnouncer creates a new capsule announcer.
func NewAnnouncer(manager *Manager, opts ...AnnouncerOption) *Announcer {
	a := &Announcer{
		manager: manager,
		dedup:   NewDeduplicator(),
		logger:  zap.NewNop(),
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// Announce publishes a capsule announcement to the capsule's declared
// orbit. Retained for back-compat / named-orbit callers; the node now
// announces via AnnounceOn(CapsuleControlOrbit) so every cluster member
// observes the capsule.
func (a *Announcer) Announce(ctx context.Context, c *capsule.Capsule) error {
	return a.AnnounceOn(ctx, c, c.Spec.Orbit)
}

// AnnounceOn publishes a capsule announcement on the given logical orbit
// (e.g. orbit.CapsuleControlOrbit for the cluster-wide control plane).
// The capsule's declared Spec.Orbit is still carried in the payload as a
// gravity/affinity hint regardless of the transport orbit.
func (a *Announcer) AnnounceOn(ctx context.Context, c *capsule.Capsule, orbitName string) error {
	announcement := &capsulePb.CapsuleAnnouncement{
		Capsule:        capsuleToProto(c),
		AnnouncingNode: a.nodeID,
	}

	payload, err := proto.Marshal(announcement)
	if err != nil {
		return fmt.Errorf("failed to marshal announcement: %w", err)
	}

	data, err := a.buildSignedMessage("announcement", payload)
	if err != nil {
		return err
	}

	if err := a.manager.Publish(ctx, orbitName, data); err != nil {
		a.logger.Error("Capsule announcement failed",
			zap.String("capsule_id", c.ID.String()),
			zap.String("name", c.Spec.Name),
			zap.String("cluster", c.ClusterID),
			zap.String("orbit", orbitName),
			zap.String("hint_orbit", c.Spec.Orbit))
		return fmt.Errorf("failed to publish announcement: %w", err)
	}

	a.logger.Info("capsule announced",
		zap.String("capsule_id", c.ID.String()),
		zap.String("name", c.Spec.Name),
		zap.String("cluster", c.ClusterID),
		zap.String("orbit", orbitName),
		zap.String("hint_orbit", c.Spec.Orbit))
	return nil
}

// UpdateStatus publishes a capsule status update on the capsule's declared
// orbit. Prefer UpdateStatusOn(CapsuleControlOrbit) so every cluster member
// observes the transition.
func (a *Announcer) UpdateStatus(ctx context.Context, c *capsule.Capsule) error {
	return a.UpdateStatusOn(ctx, c, c.Spec.Orbit)
}

// UpdateStatusOn publishes a capsule status update on the given logical orbit.
func (a *Announcer) UpdateStatusOn(ctx context.Context, c *capsule.Capsule, orbitName string) error {
	update := &capsulePb.CapsuleStatusUpdate{
		CapsuleId: c.ID.String(),
		Status:    string(c.Status),
		Replicas:  replicaStatesToProto(c.Replicas),
		Momentum: &capsulePb.MomentumState{
			Current:      c.Momentum.Current,
			Base:         c.Momentum.Base,
			LastAdjusted: timestamppb.New(c.Momentum.LastAdjusted),
		},
		Timestamp: timestamppb.Now(),
	}

	payload, err := proto.Marshal(update)
	if err != nil {
		return fmt.Errorf("failed to marshal status update: %w", err)
	}

	data, err := a.buildSignedMessage("status", payload)
	if err != nil {
		return err
	}

	if err := a.manager.Publish(ctx, orbitName, data); err != nil {
		return fmt.Errorf("failed to publish status update: %w", err)
	}

	a.logger.Debug("capsule status updated",
		zap.String("capsule_id", c.ID.String()),
		zap.String("cluster", c.ClusterID),
		zap.String("orbit", orbitName),
		zap.String("status", string(c.Status)))
	return nil
}

// Withdraw publishes a capsule withdrawal (deleted/stopped/replaced).
func (a *Announcer) Withdraw(ctx context.Context, orbitName string, capsuleID capsule.CapsuleID, reason string) error {
	withdrawal := &capsulePb.CapsuleWithdrawal{
		CapsuleId: capsuleID.String(),
		Reason:    reason,
	}

	payload, err := proto.Marshal(withdrawal)
	if err != nil {
		return fmt.Errorf("failed to marshal withdrawal: %w", err)
	}

	data, err := a.buildSignedMessage("withdrawal", payload)
	if err != nil {
		return err
	}

	if err := a.manager.Publish(ctx, orbitName, data); err != nil {
		return fmt.Errorf("failed to publish withdrawal: %w", err)
	}

	a.logger.Info("capsule withdrawn",
		zap.String("capsule_id", capsuleID.String()),
		zap.String("orbit", orbitName),
		zap.String("reason", reason))
	return nil
}

// buildSignedMessage creates an envelope, signs it, and returns the marshaled bytes.
// If no signer is configured, the signature field is left empty (useful for tests).
func (a *Announcer) buildSignedMessage(msgType string, payload []byte) ([]byte, error) {
	msg := &capsulePb.OrbitMessage{
		Type:      msgType,
		Payload:   payload,
		SenderId:  a.nodeID,
		Timestamp: timestamppb.Now(),
	}

	if a.signer != nil {
		content := canonicalContent(msg)
		sig, err := a.signer.Sign(content)
		if err != nil {
			return nil, fmt.Errorf("failed to sign %s message: %w", msgType, err)
		}
		msg.Signature = sig
	}

	data, err := proto.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal orbit message: %w", err)
	}
	return data, nil
}

// HandleMessage processes an incoming orbit message.
// Returns the message type and parsed payload, or an error.
func (a *Announcer) HandleMessage(data []byte) (string, proto.Message, error) {
	if a.dedup.IsDuplicate(data) {
		return "", nil, fmt.Errorf("duplicate message")
	}

	var msg capsulePb.OrbitMessage
	if err := proto.Unmarshal(data, &msg); err != nil {
		return "", nil, fmt.Errorf("failed to unmarshal orbit message: %w", err)
	}

	// Reject stale messages
	if msg.Timestamp != nil {
		age := time.Since(msg.Timestamp.AsTime())
		if age > MaxMessageAge {
			return "", nil, fmt.Errorf("stale message (age=%v)", age)
		}
	}

	// Verify signature if a verifier is configured.
	if a.verifier != nil {
		if len(msg.Signature) == 0 {
			return "", nil, fmt.Errorf("missing signature")
		}
		// Zero the signature field for canonical content reconstruction.
		sig := msg.Signature
		msg.Signature = nil
		content := canonicalContent(&msg)
		msg.Signature = sig

		if !a.verifier.Verify(msg.SenderId, content, sig) {
			return "", nil, fmt.Errorf("invalid signature from sender %q", msg.SenderId)
		}
	}

	switch msg.Type {
	case "announcement":
		var announcement capsulePb.CapsuleAnnouncement
		if err := proto.Unmarshal(msg.Payload, &announcement); err != nil {
			return "", nil, fmt.Errorf("failed to unmarshal announcement: %w", err)
		}
		return msg.Type, &announcement, nil

	case "status":
		var update capsulePb.CapsuleStatusUpdate
		if err := proto.Unmarshal(msg.Payload, &update); err != nil {
			return "", nil, fmt.Errorf("failed to unmarshal status update: %w", err)
		}
		return msg.Type, &update, nil

	case "withdrawal":
		var withdrawal capsulePb.CapsuleWithdrawal
		if err := proto.Unmarshal(msg.Payload, &withdrawal); err != nil {
			return "", nil, fmt.Errorf("failed to unmarshal withdrawal: %w", err)
		}
		return msg.Type, &withdrawal, nil

	default:
		return "", nil, fmt.Errorf("unknown orbit message type %q", msg.Type)
	}
}

// --- Proto conversion helpers ---

func capsuleToProto(c *capsule.Capsule) *capsulePb.Capsule {
	return &capsulePb.Capsule{
		Id:        c.ID.String(),
		ClusterId: c.ClusterID,
		Spec:      specToProto(&c.Spec),
		Status:    string(c.Status),
		Replicas:  replicaStatesToProto(c.Replicas),
		Version:   c.Version,
		CreatedAt: timestamppb.New(c.CreatedAt),
		UpdatedAt: timestamppb.New(c.UpdatedAt),
		Momentum: &capsulePb.MomentumState{
			Current:      c.Momentum.Current,
			Base:         c.Momentum.Base,
			LastAdjusted: timestamppb.New(c.Momentum.LastAdjusted),
		},
	}
}

func specToProto(s *capsule.CapsuleSpec) *capsulePb.CapsuleSpec {
	pb := &capsulePb.CapsuleSpec{
		Name:        s.Name,
		Image:       s.Image,
		ImageDigest: s.ImageDigest,
		Orbit:       s.Orbit,
		Tier:        string(s.Tier),
		Labels:      s.Labels,
		Resources: &capsulePb.ResourceRequirements{
			CpuCores: s.Resources.CPUCores,
			MemoryMb: s.Resources.MemoryMB,
			DiskMb:   s.Resources.DiskMB,
		},
		Replicas: &capsulePb.ReplicaConfig{
			Min:   s.Replicas.Min,
			Max:   s.Replicas.Max,
			Exact: s.Replicas.Exact,
		},
		Runtime: runtimeConfigToProto(&s.Runtime),
		MomentumConfig: &capsulePb.MomentumConfig{
			Base:               s.MomentumConfig.Base,
			BoostOnTraffic:     s.MomentumConfig.BoostOnTraffic,
			ReduceOnIdle:       s.MomentumConfig.ReduceOnIdle,
			IdleTimeoutSeconds: int32(s.MomentumConfig.IdleTimeout.Seconds()),
		},
	}

	for _, rule := range s.ScalingRules {
		pb.ScalingRules = append(pb.ScalingRules, &capsulePb.ScalingRule{
			Name:            rule.Name,
			Trigger:         string(rule.Trigger),
			Conditions:      rule.Conditions,
			Action:          string(rule.Action),
			CooldownSeconds: int32(rule.Cooldown.Seconds()),
		})
	}

	for _, rule := range s.PlacementRules {
		pb.PlacementRules = append(pb.PlacementRules, &capsulePb.PlacementRule{
			Name:        rule.Name,
			Type:        string(rule.Type),
			Mode:        string(rule.Mode),
			TargetNames: rule.Names,
			Labels:      rule.Labels,
			Required:    rule.Required,
		})
	}

	// Group fields (Phase 10). Kind defaults to UNSPECIFIED when the Go
	// CapsuleKind is empty; receivers treat that as Capsule.
	pb.Kind = capsuleKindToProto(s.Kind)
	pb.GroupId = s.GroupID.String()
	pb.GroupMember = s.GroupMember
	if s.Group != nil {
		pb.Group = groupSpecToProto(s.Group)
	}

	return pb
}

// runtimeConfigToProto serializes the FULL runtime config for gossip. Every
// field must be carried: a capsule is created (and its CUE parsed) on a single
// origin node, then gossiped to the rest — so any field omitted here is
// silently lost on every non-origin node. Dropping Network.Ports, for example,
// left gossiped replicas cold-starting with no published host port while the
// origin node's replica had one (the "only 1 of N replicas has a port" bug).
func runtimeConfigToProto(r *capsule.RuntimeConfig) *capsulePb.RuntimeConfig {
	pb := &capsulePb.RuntimeConfig{
		Env:                  r.Env,
		StatsIntervalSeconds: int32(r.StatsInterval.Seconds()),
		Network: &capsulePb.NetworkConfig{
			Mode: string(r.Network.Mode),
		},
		FailurePolicy: &capsulePb.FailurePolicy{
			RestartLimit:           int32(r.FailurePolicy.RestartLimit),
			MaxNodeAttempts:        int32(r.FailurePolicy.MaxNodeAttempts),
			GracefulTimeoutSeconds: int32(r.FailurePolicy.GracefulTimeout.Seconds()),
		},
		LogRetention: &capsulePb.LogRetention{
			MaxFileSizeMb: int32(r.LogRetention.MaxFileSizeMB),
			MaxFiles:      int32(r.LogRetention.MaxFiles),
		},
		Snapshot: &capsulePb.SnapshotConfig{
			MaxPerCapsule: int32(r.SnapshotConfig.MaxPerCapsule),
			TtlSeconds:    int32(r.SnapshotConfig.TTL.Seconds()),
		},
	}
	for _, p := range r.Network.Ports {
		pb.Network.Ports = append(pb.Network.Ports, &capsulePb.PortMapping{
			Name:          p.Name,
			ContainerPort: uint32(p.ContainerPort),
			HostPort:      uint32(p.HostPort),
			Protocol:      p.Protocol,
		})
	}
	if r.HealthCheck != nil {
		pb.HealthCheck = &capsulePb.HealthCheck{
			Type:                string(r.HealthCheck.Type),
			Path:                r.HealthCheck.Path,
			Port:                uint32(r.HealthCheck.Port),
			IntervalSeconds:     int32(r.HealthCheck.Interval.Seconds()),
			TimeoutSeconds:      int32(r.HealthCheck.Timeout.Seconds()),
			Retries:             int32(r.HealthCheck.Retries),
			InitialDelaySeconds: int32(r.HealthCheck.InitialDelay.Seconds()),
		}
	}
	if r.Registry != nil {
		pb.Registry = &capsulePb.RegistryAuth{
			Url:               r.Registry.URL,
			UsernameEncrypted: r.Registry.UsernameEncrypted,
			PasswordEncrypted: r.Registry.PasswordEncrypted,
		}
	}
	return pb
}

// capsuleKindToProto maps the Go CapsuleKind enum onto the proto enum
// values. Empty Go-side maps to UNSPECIFIED (receivers default to
// Capsule), preserving backward compatibility with rows persisted
// before the Phase 10 schema migration.
func capsuleKindToProto(k capsule.CapsuleKind) capsulePb.CapsuleKind {
	switch k {
	case capsule.CapsuleKindEnum.Group():
		return capsulePb.CapsuleKind_CAPSULE_KIND_GROUP
	case capsule.CapsuleKindEnum.Capsule():
		return capsulePb.CapsuleKind_CAPSULE_KIND_CAPSULE
	default:
		return capsulePb.CapsuleKind_CAPSULE_KIND_UNSPECIFIED
	}
}

// colocationToProto maps the Go ColocationMode onto the proto enum.
// Empty Go-side maps to UNSPECIFIED.
func colocationToProto(m capsule.ColocationMode) capsulePb.ColocationMode {
	switch m {
	case capsule.ColocationModeEnum.SameNode():
		return capsulePb.ColocationMode_COLOCATION_MODE_SAME_NODE
	case capsule.ColocationModeEnum.SameOrbit():
		return capsulePb.ColocationMode_COLOCATION_MODE_SAME_ORBIT
	default:
		return capsulePb.ColocationMode_COLOCATION_MODE_UNSPECIFIED
	}
}

// groupSpecToProto converts a Go GroupSpec to its proto representation.
// Members are converted via specToProto (recursive — but a member's
// CapsuleSpec is Kind=Capsule and has no Group, so recursion terminates).
func groupSpecToProto(g *capsule.GroupSpec) *capsulePb.GroupSpec {
	if g == nil {
		return nil
	}
	pb := &capsulePb.GroupSpec{
		Colocation:    colocationToProto(g.Colocation),
		CascadeDelete: g.CascadeDelete,
	}
	for _, mid := range g.MemberIDs {
		pb.MemberIds = append(pb.MemberIds, mid.String())
	}
	for _, m := range g.Members {
		mPb := &capsulePb.MemberSpec{
			Name: m.Name,
			Spec: specToProto(&m.Spec),
		}
		pb.Members = append(pb.Members, mPb)
		if len(m.DependsOn) > 0 {
			if pb.Deps == nil {
				pb.Deps = make(map[string]*capsulePb.MemberDeps)
			}
			pb.Deps[m.Name] = &capsulePb.MemberDeps{
				DependsOn: append([]string(nil), m.DependsOn...),
			}
		}
	}
	return pb
}

func replicaStatesToProto(replicas []capsule.ReplicaState) []*capsulePb.ReplicaState {
	var result []*capsulePb.ReplicaState
	for _, r := range replicas {
		result = append(result, &capsulePb.ReplicaState{
			ReplicaId: string(r.ReplicaID),
			NodeId:    r.NodeID,
			Status:    string(r.Status),
			StartedAt: timestamppb.New(r.StartedAt),
			Ip:        r.IP,
			Ports:     portBindingsToProto(r.Ports),
			// O18 binding key — the frozen (epoch, score, offset) tuple must
			// ride inside the gossiped ReplicaState so every node resolves a
			// double-win from the wire alone, never recomputing.
			Epoch:             r.Epoch,
			ClaimScore:        r.ClaimScore,
			ClaimOffsetMicros: r.ClaimOffsetMicros,
		})
	}
	return result
}

// portBindingsToProto lifts resolved per-replica host-port bindings onto the
// gossip wire so peers observe the ACTUAL host ports of a running replica
// (auto ports are runtime allocations absent from the spec).
func portBindingsToProto(bindings []capsule.PortBinding) []*capsulePb.PortBinding {
	if len(bindings) == 0 {
		return nil
	}
	out := make([]*capsulePb.PortBinding, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, &capsulePb.PortBinding{
			Name:          b.Name,
			ContainerPort: uint32(b.ContainerPort),
			HostPort:      uint32(b.HostPort),
		})
	}
	return out
}
