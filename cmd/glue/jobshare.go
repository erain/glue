// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/erain/glue/internal/jobclient"
	"github.com/erain/glue/internal/qr"
)

func writeShareJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

type jobShareOpts struct {
	role    string
	label   string
	ttl     string
	appOnly bool
	qr      bool
	asJSON  bool
}

func openShareClient(conn jobclient.Config, ucfg *userConfig, httpClient httpDoer) (*jobclient.Client, error) {
	if strings.TrimSpace(conn.ServerURL) == "" && strings.TrimSpace(os.Getenv("GLUE_SERVER")) == "" && ucfg != nil && strings.TrimSpace(ucfg.PublicURL) != "" {
		conn.ServerURL = ucfg.PublicURL
	}
	return jobclient.New(conn, httpClient)
}

func runJobShareSubcommand(ctx context.Context, sub string, pos []string, conn jobclient.Config, ucfg *userConfig, opts jobShareOpts, stdout io.Writer, httpClient httpDoer) error {
	cli, err := openShareClient(conn, ucfg, httpClient)
	if err != nil {
		return err
	}
	switch sub {
	case "share":
		sh, err := cli.CreateShare(ctx, pos[0], jobclient.CreateShareRequest{
			Role:    opts.role,
			Label:   opts.label,
			AppOnly: opts.appOnly,
			TTL:     opts.ttl,
		})
		if err != nil {
			return err
		}
		if opts.asJSON {
			return writeShareJSON(stdout, sh)
		}
		scope := "workspace"
		if sh.AppOnly {
			scope = "app-only"
		}
		fmt.Fprintf(stdout, "share %s created (%s, %s)\n", sh.ID, sh.Role, scope)
		fmt.Fprintf(stdout, "  url: %s\n", cmp.Or(sh.URL, "/s/"+sh.Token))
		if sh.ExpiresAt != nil {
			fmt.Fprintf(stdout, "  expires: %s\n", sh.ExpiresAt.UTC().Format(time.RFC3339))
		}
		if opts.qr {
			target := cmp.Or(sh.URL, "/s/"+sh.Token)
			art, err := qr.Render(target)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "\n%s", art)
		}
		return nil
	case "shares":
		list, err := cli.ListShares(ctx, pos[0])
		if err != nil {
			return err
		}
		if opts.asJSON {
			return writeShareJSON(stdout, map[string]any{"shares": list})
		}
		if len(list) == 0 {
			_, err := fmt.Fprintln(stdout, "no shares for this job")
			return err
		}
		for _, sh := range list {
			state := "active"
			if sh.RevokedAt != nil {
				state = "revoked"
			} else if sh.ExpiresAt != nil && !time.Now().UTC().Before(*sh.ExpiresAt) {
				state = "expired"
			}
			scope := "workspace"
			if sh.AppOnly {
				scope = "app-only"
			}
			exp := "never"
			if sh.ExpiresAt != nil {
				exp = sh.ExpiresAt.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\texpires=%s\t%s\n", sh.ID, sh.Role, scope, state, exp, sh.Label)
		}
		return nil
	case "unshare":
		if len(pos) < 2 {
			return errors.New("usage: glue job unshare <job-id> <share-id>")
		}
		if err := cli.RevokeShare(ctx, pos[0], pos[1]); err != nil {
			return err
		}
		if opts.asJSON {
			return writeShareJSON(stdout, map[string]any{"id": pos[1], "job_id": pos[0], "revoked": true})
		}
		_, err := fmt.Fprintf(stdout, "revoked share %s for %s\n", pos[1], pos[0])
		return err
	default:
		return fmt.Errorf("unknown share subcommand %q", sub)
	}
}
