package login

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/SKevo18/vue-ai-component/go/aiserver"
)

// files keeps each sign-in in a JSON file of its own, readable only by the hub's user. cah login writes a new sign-in
// while cah serve may refresh another, so every write replaces the file whole.
type files struct {
	dir string
}

type credential struct {
	Access    string    `json:"access"`
	Refresh   string    `json:"refresh"`
	ExpiresAt time.Time `json:"expires_at"`
	AccountID string    `json:"account_id,omitempty"`
	Email     string    `json:"email,omitempty"`
	ProjectID string    `json:"project_id,omitempty"`
}

func (f files) path(service string) string { return filepath.Join(f.dir, service+".json") }

// read returns the stored sign-in of the service, nil without one.
func (f files) read(service string) (*credential, error) {
	raw, err := os.ReadFile(f.path(service))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c credential
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func (f files) Accounts(*http.Request, string) (map[string]aiserver.Account, error) {
	out := map[string]aiserver.Account{}
	for _, service := range services {
		c, err := f.read(service)
		if err != nil {
			return nil, err
		}
		if c != nil {
			out[service] = aiserver.Account{Email: c.Email, AccountID: c.AccountID, ExpiresAt: c.ExpiresAt}
		}
	}
	return out, nil
}

func (f files) Load(_ *http.Request, _, service string) (*aiserver.Credential, error) {
	c, err := f.read(service)
	if err != nil || c == nil {
		return nil, err
	}
	return &aiserver.Credential{Access: c.Access, Refresh: c.Refresh, ExpiresAt: c.ExpiresAt, AccountID: c.AccountID, Email: c.Email, ProjectID: c.ProjectID}, nil
}

func (f files) Save(_ *http.Request, _, service string, c *aiserver.Credential) error {
	raw, err := json.MarshalIndent(credential{Access: c.Access, Refresh: c.Refresh, ExpiresAt: c.ExpiresAt, AccountID: c.AccountID, Email: c.Email, ProjectID: c.ProjectID}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(f.dir, "."+service+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), f.path(service))
}

func (f files) Delete(_ *http.Request, _, service string) error {
	if err := os.Remove(f.path(service)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
