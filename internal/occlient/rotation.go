package occlient

import (
	"context"
	"fmt"
	"path/filepath"
)

func (c *Client) refresh(ctx context.Context) error {
	_, err := c.refreshChanged(ctx)
	return err
}
func (c *Client) refreshChanged(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if c.ServiceFile == "" {
		return false, nil
	}
	service, err := LoadService(c.ServiceFile)
	if err != nil {
		return false, err
	}
	if service.URL == c.BaseURL && service.Password == c.Password {
		return false, nil
	}
	version, err := ProbeContext(ctx, service.URL, c.Username, service.Password, c.HTTP)
	if err != nil {
		return false, err
	}
	if version != APIV2 {
		return false, fmt.Errorf("replacement OpenCode service is not V2")
	}
	replacement := Client{BaseURL: service.URL, Username: c.Username, Password: service.Password, Version: version, HTTP: c.HTTP}
	if c.SessionID != "" {
		session, err := replacement.GetSession(ctx, c.SessionID)
		if err != nil {
			return false, err
		}
		if c.Directory != "" && (session.Directory == "" || canonicalDirectory(session.Directory) != canonicalDirectory(c.Directory)) {
			return false, fmt.Errorf("replacement OpenCode session directory changed")
		}
	}
	c.BaseURL = service.URL
	c.Password = service.Password
	c.Version = version
	return true, nil
}
func canonicalDirectory(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(dir)
}
