package acp

// Ports src/external-summary-credentials.ts: the private credential store
// (os.ReadFile/WriteFile, permission and symlink checks, lock file, atomic
// rename) and the env:/secret: reference resolver. The proxy's default path
// (`${configFile()}.summary-credentials.json`) is not ported because the config
// module is out of this slice; callers pass the path explicitly.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const maxCredentialStoreBytes = 256 * 1024

var envReferencePattern = regexp.MustCompile(`^env:[A-Za-z_][A-Za-z0-9_]*$`)

func validCredentialKey(value string) bool {
	if value == "" || utf16Units(value) > 8192 {
		return false
	}
	for _, r := range value {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// SummaryCredentialState mirrors SummaryCredentialState.
type SummaryCredentialState string

const (
	SummaryCredentialConfigured       SummaryCredentialState = "configured"
	SummaryCredentialMissing          SummaryCredentialState = "missing"
	SummaryCredentialInvalidValue     SummaryCredentialState = "invalid_value"
	SummaryCredentialStoreUnreadable  SummaryCredentialState = "store_unreadable"
	SummaryCredentialInvalidReference SummaryCredentialState = "invalid_reference"
)

// DescribeCredentialState mirrors describeCredentialState.
func DescribeCredentialState(reference string, state SummaryCredentialState) string {
	switch state {
	case SummaryCredentialConfigured:
		return reference + " resolves to a usable credential"
	case SummaryCredentialMissing:
		if strings.HasPrefix(reference, "env:") {
			return "environment variable " + reference[4:] + " is not set"
		}
		return "credential \"" + reference[7:] + "\" is not in the private store"
	case SummaryCredentialInvalidValue:
		return "environment variable " + reference[4:] + " holds an unusable value (empty, whitespace/control characters, or over 8192 chars)"
	case SummaryCredentialStoreUnreadable:
		return "the private credential store is unreadable (permissions or contents)"
	}
	return reference + " is not a valid credential reference"
}

// SummaryCredentialStore mirrors SummaryCredentialStore. A nil Env means the
// process environment.
type SummaryCredentialStore struct {
	Path string
	Env  map[string]string
}

// NewSummaryCredentialStore mirrors `new SummaryCredentialStore(path)`.
func NewSummaryCredentialStore(path string, env map[string]string) *SummaryCredentialStore {
	return &SummaryCredentialStore{Path: path, Env: env}
}

func (store *SummaryCredentialStore) lookupEnv(name string) (string, bool) {
	if store.Env != nil {
		value, ok := store.Env[name]
		return value, ok
	}
	return os.LookupEnv(name)
}

func (store *SummaryCredentialStore) read() (map[string]string, error) {
	values := map[string]string{}
	info, err := os.Lstat(store.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return values, nil
		}
		return nil, errors.New("External summary credentials unavailable; repair the private store permissions or contents")
	}
	unreadable := errors.New("External summary credentials unavailable; repair the private store permissions or contents")
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, unreadable
	}
	if os.PathSeparator == '/' && info.Mode().Perm()&0o077 != 0 {
		return nil, unreadable
	}
	if info.Size() > maxCredentialStoreBytes {
		return nil, unreadable
	}
	raw, err := os.ReadFile(store.Path)
	if err != nil {
		return nil, unreadable
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, unreadable
	}
	for name, rawValue := range data {
		key, ok := rawValue.(string)
		if !ValidSummaryCredentialName(name) || !ok || !validCredentialKey(key) {
			return nil, unreadable
		}
		values[name] = key
	}
	return values, nil
}

// Resolve mirrors resolve. ok=false is the upstream `undefined`; an error is a
// thrown Error.
func (store *SummaryCredentialStore) Resolve(reference string) (string, bool, error) {
	var value string
	var present bool
	if envReferencePattern.MatchString(reference) {
		value, present = store.lookupEnv(reference[4:])
	} else if strings.HasPrefix(reference, "secret:") && ValidSummaryCredentialName(reference[7:]) {
		values, err := store.read()
		if err != nil {
			return "", false, err
		}
		value, present = values[reference[7:]]
	} else {
		return "", false, errors.New("Invalid external summary credential reference")
	}
	if !present {
		return "", false, nil
	}
	if !validCredentialKey(value) {
		return "", false, errors.New("Invalid external summary credential")
	}
	return value, true, nil
}

// Configured mirrors configured.
func (store *SummaryCredentialStore) Configured(reference string) bool {
	value, present, err := store.Resolve(reference)
	return err == nil && present && value != ""
}

// Status mirrors status.
func (store *SummaryCredentialStore) Status(reference string) SummaryCredentialState {
	if envReferencePattern.MatchString(reference) {
		value, present := store.lookupEnv(reference[4:])
		if !present {
			return SummaryCredentialMissing
		}
		if !validCredentialKey(value) {
			return SummaryCredentialInvalidValue
		}
		return SummaryCredentialConfigured
	}
	if strings.HasPrefix(reference, "secret:") && ValidSummaryCredentialName(reference[7:]) {
		values, err := store.read()
		if err != nil {
			return SummaryCredentialStoreUnreadable
		}
		if _, present := values[reference[7:]]; !present {
			return SummaryCredentialMissing
		}
		return SummaryCredentialConfigured
	}
	return SummaryCredentialInvalidReference
}

func randomUUIDv4() string {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	bytes[6] = (bytes[6] & 0x0f) | 0x40
	bytes[8] = (bytes[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(bytes[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}

// Set mirrors set(name, key|null). nil removes the entry.
func (store *SummaryCredentialStore) Set(name string, key *string) error {
	if !ValidSummaryCredentialName(name) || (key != nil && !validCredentialKey(*key)) {
		return errors.New("Invalid external summary credential")
	}
	if err := os.MkdirAll(filepath.Dir(store.Path), 0o700); err != nil {
		return errors.New("External summary credential store is locked or unavailable")
	}
	lockPath := store.Path + ".lock"
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.New("External summary credential store is locked or unavailable")
	}
	temp := store.Path + "." + randomUUIDv4() + ".tmp"
	values, readErr := store.read()
	if readErr != nil {
		values = map[string]string{}
	}
	if key == nil {
		delete(values, name)
	} else {
		values[name] = *key
	}
	if len(values) > 16 {
		lock.Close()
		os.Remove(lockPath)
		return errors.New("External summary credential store is full")
	}
	serialized, err := json.Marshal(values)
	if err != nil {
		lock.Close()
		os.Remove(lockPath)
		return err
	}
	payload := append(serialized, '\n')
	if len(payload) > maxCredentialStoreBytes {
		lock.Close()
		os.Remove(lockPath)
		return errors.New("External summary credential store is full")
	}
	file, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		lock.Close()
		os.Remove(lockPath)
		return errors.New("External summary credential store is locked or unavailable")
	}
	if _, err := file.Write(payload); err != nil {
		file.Close()
		os.Remove(temp)
		lock.Close()
		os.Remove(lockPath)
		return err
	}
	file.Sync()
	file.Close()
	if err := os.Rename(temp, store.Path); err != nil {
		os.Remove(temp)
		lock.Close()
		os.Remove(lockPath)
		return err
	}
	lock.Close()
	os.Remove(lockPath)
	return nil
}

// Check reports the store's readability without resolving a reference (used by
// tests and hosts that surface configuration problems).
func (store *SummaryCredentialStore) Check() error {
	if _, err := store.read(); err != nil {
		return err
	}
	return nil
}

// String renders the store path (diagnostics only).
func (store *SummaryCredentialStore) String() string {
	return fmt.Sprintf("credentials(%s)", store.Path)
}
