package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zibyn/orrery/internal/keyring"
	"github.com/zibyn/orrery/internal/store"
)

// A Sandbox's `secrets` mapping is snapshotted into `sandboxes.secret_env_ct`
// at every start, and an Exec's into `execs.secret_env_ct` at creation; a
// StartExec decrypts both into `secret_env` (schema.md).

// secretEnvEntry is one variable of a Sandbox's Secret snapshot. The value
// stays the owner-bound ciphertext from the secrets table; only the Control
// Plane decrypts it, per StartExec.
type secretEnvEntry struct {
	Name       string `json:"name"`
	KeyID      string `json:"key_id"`
	Ciphertext []byte `json:"ciphertext"`
}

// secretEnvSnapshot is `sandboxes.secret_env_ct`: ENV_NAME → Secret. It keeps
// the Secret names so the next start can re-resolve them.
type secretEnvSnapshot map[string]secretEnvEntry

func encodeSecretEnv(snapshot secretEnvSnapshot) ([]byte, error) {
	if len(snapshot) == 0 {
		return nil, nil
	}
	return json.Marshal(snapshot)
}

func decodeSecretEnv(raw []byte) (secretEnvSnapshot, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var snapshot secretEnvSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, fmt.Errorf("decode Secret snapshot: %w", err)
	}
	return snapshot, nil
}

// secretEnvRefs turns the create request's {ENV_NAME: secret_name} into
// name references; resolveSecretEnv fills in the ciphertexts.
func secretEnvRefs(mapping map[string]string) secretEnvSnapshot {
	if len(mapping) == 0 {
		return nil
	}
	refs := make(secretEnvSnapshot, len(mapping))
	for env, name := range mapping {
		refs[env] = secretEnvEntry{Name: name}
	}
	return refs
}

// resolveSecretEnv copies each named Secret's current ciphertext into a new
// snapshot (schema.md). The first name that no longer exists is reported and
// stops the walk; lookups are cached per name so a mapping that repeats one
// Secret costs one query, and a 1 MiB body cannot turn into a query storm.
func resolveSecretEnv(ctx context.Context, q *store.Queries, ownerID uuid.UUID, refs secretEnvSnapshot) (secretEnvSnapshot, []string, error) {
	envNames := make([]string, 0, len(refs))
	for env := range refs {
		envNames = append(envNames, env)
	}
	slices.Sort(envNames)
	resolved := make(secretEnvSnapshot, len(refs))
	cache := make(map[string]secretEnvEntry, len(refs))
	for _, env := range envNames {
		entry := refs[env]
		if cached, ok := cache[entry.Name]; ok {
			resolved[env] = cached
			continue
		}
		secret, err := q.GetSecretByName(ctx, store.GetSecretByNameParams{
			OwnerID: ownerID, Name: entry.Name,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, []string{entry.Name}, nil
		}
		if err != nil {
			return nil, nil, err
		}
		entry = secretEnvEntry{
			Name: secret.Name, KeyID: secret.KeyID, Ciphertext: secret.Ciphertext,
		}
		cache[entry.Name] = entry
		resolved[env] = entry
	}
	return resolved, nil, nil
}

// writeSecretSnapshot resolves refs and returns the snapshot bytes plus the
// resolved entries for the Audit Record. A missing Secret writes a problem
// with missingCode.
func (s *Server) writeSecretSnapshot(w http.ResponseWriter, ctx context.Context, q *store.Queries, ownerID uuid.UUID, refs secretEnvSnapshot, missingCode string) ([]byte, secretEnvSnapshot, bool) {
	resolved, missing, err := resolveSecretEnv(ctx, q, ownerID, refs)
	if err != nil {
		s.internal(w, "resolve Secrets", err)
		return nil, nil, false
	}
	if len(missing) > 0 {
		writeProblem(w, missingCode, "no such Secret: "+strings.Join(missing, ", "))
		return nil, nil, false
	}
	raw, err := encodeSecretEnv(resolved)
	if err != nil {
		s.internal(w, "encode Secret snapshot", err)
		return nil, nil, false
	}
	return raw, resolved, true
}

// referencedSecretNames is the distinct Secret names a Sandbox was created
// with, for the Audit Record. Never a value.
func referencedSecretNames(snapshot secretEnvSnapshot) []string {
	seen := make(map[string]struct{}, len(snapshot))
	names := make([]string, 0, len(snapshot))
	for _, entry := range snapshot {
		if _, ok := seen[entry.Name]; ok {
			continue
		}
		seen[entry.Name] = struct{}{}
		names = append(names, entry.Name)
	}
	slices.Sort(names)
	return names
}

// decryptSecretEnv opens the snapshots for one StartExec, a later one
// overriding an earlier one's names: the Sandbox's, then the Exec's. The key
// stays in the Control Plane; the Agent only relays the values
// (node-protocol.md).
func decryptSecretEnv(keys *keyring.Keyring, ownerID uuid.UUID, raws ...[]byte) (map[string]string, error) {
	merged := secretEnvSnapshot{}
	for _, raw := range raws {
		snapshot, err := decodeSecretEnv(raw)
		if err != nil {
			return nil, err
		}
		maps.Copy(merged, snapshot)
	}
	if len(merged) == 0 {
		return nil, nil
	}
	if keys == nil {
		return nil, errors.New("secret storage is not configured")
	}
	env := make(map[string]string, len(merged))
	for name, entry := range merged {
		value, err := keys.Decrypt(entry.Ciphertext, entry.KeyID, []byte(ownerID.String()))
		if err != nil {
			return nil, fmt.Errorf("decrypt Secret %s: %w", entry.Name, err)
		}
		env[name] = string(value)
	}
	return env, nil
}

// checkSecretEnv applies the key rules to a `secrets` mapping and requires
// Secret storage when it is not empty, writing the problem otherwise. Sandbox
// and Exec creation share it (api.md §4).
func (s *Server) checkSecretEnv(w http.ResponseWriter, refs secretEnvSnapshot) bool {
	if len(refs) == 0 {
		return true
	}
	for _, env := range slices.Sorted(maps.Keys(refs)) {
		if code, detail := secretEnvNameProblem(env); code != "" {
			writeProblem(w, code, detail)
			return false
		}
	}
	return s.requireSecrets(w)
}

// secretEnvNameProblem applies the Secret name rules to an environment
// variable name in a Sandbox's or an Exec's secrets mapping. The platform injects these
// variables, so the same reserved names are off limits (ticket #75,
// the whole-system model).
func secretEnvNameProblem(name string) (code, detail string) {
	if !validDisplayName(name) || strings.ContainsAny(name, "=\x00") {
		return "invalid_request", "secrets keys must be non-empty, trimmed, and contain no '=' or NUL"
	}
	if reservedSecretName(name) {
		return "invalid_request", "secrets keys may not use a reserved name: LD_*, ORRERY_*, PATH and HOME are not allowed"
	}
	return "", ""
}
