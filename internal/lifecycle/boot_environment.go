package lifecycle

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/sealed"
)

const bootEnvironmentTTL = 5 * time.Minute

type bootEnvironmentIntent = registry.BootEnvironmentIntent

type bootEnvironmentMaterial struct {
	Operation string            `json:"operation_id"`
	Expected  rt.LaunchBinding  `json:"expected"`
	Values    map[string]string `json:"values"`
	Nonce     string            `json:"nonce"`
}

func bootEnvironmentFailure(err error) error {
	switch {
	case errors.Is(err, environment.ErrMissing):
		return &Failure{Code: "ENVIRONMENT_REFERENCE_MISSING", Message: err.Error()}
	case errors.Is(err, environment.ErrUnavailable):
		return &Failure{Code: "ENVIRONMENT_SECRET_UNAVAILABLE", Message: err.Error()}
	default:
		return err
	}
}

func (j *Job) freezeBootEnvironment(ctx context.Context, launcher rt.NativeLauncher, launch *rt.LaunchSubmission) error {
	store := environment.New(j.DB, j.Config.StateDir)
	resolved, err := store.Resolve(ctx, j.Binding.MachineID, nil)
	if err != nil || len(resolved.Values) == 0 {
		return bootEnvironmentFailure(err)
	}
	if _, ok := launcher.(rt.BootEnvironmentLauncher); !ok {
		return rt.BootEnvironmentUnavailable()
	}
	intent, err := sealBootEnvironment(store.Secrets, launch.OperationID, launch.Expected, resolved)
	j.Intent.BootEnvironment = intent
	return err
}

func sealBootEnvironment(store *sealed.Store, operation string, expected rt.LaunchBinding, resolved environment.Resolved) (*bootEnvironmentIntent, error) {
	now := time.Now()
	expires := now.Add(bootEnvironmentTTL)
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, &Failure{Code: "BOOT_ENVIRONMENT_UNAVAILABLE", Message: "The System boot environment could not be sealed"}
	}
	defer clear(nonce[:])
	raw := JSON(bootEnvironmentMaterial{Operation: operation, Expected: expected, Values: resolved.Values, Nonce: hex.EncodeToString(nonce[:])})
	defer clear(raw)
	ref, err := store.PutBootEnvironment(raw, now, expires)
	if err != nil {
		return nil, &Failure{Code: "BOOT_ENVIRONMENT_UNAVAILABLE", Message: "The System boot environment could not be sealed"}
	}
	return &bootEnvironmentIntent{
		BootEnvironmentAttempt: rt.BootEnvironmentAttempt{Revision: rt.EnvironmentRevision(resolved.Revision), ExpiresMS: expires.UnixMilli(), Commitment: bootEnvironmentCommitment(nonce[:], resolved.Values)},
		Material:               ref,
	}, nil
}

// A boot operation's digest includes the frozen reference. Without a boot
// environment the old digest remains byte-for-byte identical.
func digestBootEnvironmentLaunch(request rt.LaunchSubmission, attempt bootEnvironmentIntent) string {
	request.RequestDigest = ""
	return fmt.Sprintf("sha256:%x", sha256.Sum256(JSON(struct {
		Launch      rt.LaunchSubmission   `json:"launch"`
		Environment bootEnvironmentIntent `json:"environment"`
	}{request, attempt})))
}

func (j *Job) systemLaunchDigest(request rt.LaunchSubmission) string {
	if j.Intent.BootEnvironment == nil {
		return launchDigest(request)
	}
	return digestBootEnvironmentLaunch(request, *j.Intent.BootEnvironment)
}

func (j *Job) submitBootEnvironment(ctx context.Context, launcher rt.NativeLauncher) (rt.OperationReceipt, error) {
	launch := *j.Intent.Launch
	intent := j.Intent.BootEnvironment
	if intent == nil {
		return launcher.SubmitLaunch(ctx, launch)
	}
	delivery, ok := launcher.(rt.BootEnvironmentLauncher)
	if !ok {
		return rt.OperationReceipt{}, rt.BootEnvironmentUnavailable()
	}
	data, err := openBootEnvironment(sealed.New(j.Config.StateDir), launch.OperationID, launch.Expected, intent)
	if err != nil {
		return rt.OperationReceipt{}, err
	}
	defer clear(data.Values)
	return delivery.SubmitLaunchEnvironment(ctx, launch, intent.BootEnvironmentAttempt, data.Nonce, data.Values)
}

func openBootEnvironment(store *sealed.Store, operation string, expected rt.LaunchBinding, intent *bootEnvironmentIntent) (bootEnvironmentMaterial, error) {
	var data bootEnvironmentMaterial
	if intent.ExpiresMS != intent.Material.Version {
		return data, bootEnvironmentMissing()
	}
	material, err := store.OpenBootEnvironment(intent.Material, time.Now())
	if err != nil {
		return data, bootEnvironmentMissing()
	}
	defer clear(material)
	if json.Unmarshal(material, &data) != nil || data.Operation != operation || data.Expected != expected || len(data.Values) == 0 {
		clear(data.Values)
		return bootEnvironmentMaterial{}, bootEnvironmentMissing()
	}
	nonce, err := hex.DecodeString(data.Nonce)
	defer clear(nonce)
	if err != nil || len(nonce) != 32 || bootEnvironmentCommitment(nonce, data.Values) != intent.Commitment {
		clear(data.Values)
		return bootEnvironmentMaterial{}, bootEnvironmentMissing()
	}
	return data, nil
}

func bootEnvironmentMissing() *Failure {
	return &Failure{Code: "BOOT_ENVIRONMENT_EXPIRED", Message: "The accepted System boot environment is expired or unavailable. Start a new operation to resolve a fresh environment."}
}

func (j *Job) releaseBootEnvironment() {
	if intent := j.Intent.BootEnvironment; intent != nil {
		if err := sealed.New(j.Config.StateDir).RemoveBootEnvironment(intent.Material); err != nil {
			slog.Warn("Could not release sealed boot environment material", "operation_id", j.Op.ID)
		}
	}
}

func (e *Engine) checkColdWakeBootEnvironment(ctx context.Context, b registry.Binding) error {
	resolved, err := environment.New(e.DB, e.Config.StateDir).Resolve(ctx, b.MachineID, nil)
	if err != nil {
		return bootEnvironmentFailure(err)
	}
	if len(resolved.Values) > 0 {
		return &Failure{Code: "BOOT_ENVIRONMENT_EXPLICIT_START_REQUIRED", Message: "Start the stopped System machine explicitly to apply its environment"}
	}
	return nil
}

// A random nonce keeps the persisted commitment from revealing low-entropy values.
func bootEnvironmentCommitment(nonce []byte, values map[string]string) string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	digest := sha256.New()
	_, _ = digest.Write(nonce)
	for _, key := range keys {
		for _, field := range []string{key, values[key]} {
			_, _ = digest.Write(binary.BigEndian.AppendUint32(nil, uint32(len(field))))
			_, _ = digest.Write([]byte(field))
		}
	}
	return fmt.Sprintf("sha256:%x", digest.Sum(nil))
}

func (e *Engine) reapBootEnvironments(now time.Time) {
	if e.Config.StateDir == "" {
		return
	}
	if err := sealed.New(e.Config.StateDir).ReapBootEnvironments(now); err != nil {
		slog.Warn("Could not reap expired boot environment deliveries")
	}
}
