package cli

import (
	"errors"
	"fmt"
	"os"

	"github.com/dave92082/goide/internal/server"
)

func (a *app) warmup([]string) error {
	if _, err := a.connect(); err != nil {
		return err
	}
	if a.json {
		return a.printJSON(map[string]any{"root": a.tree.Root, "ready": true, "goFiles": len(a.tree.Files)})
	}
	a.printf("ready: %s, %s\n", a.tree.Root, plural(len(a.tree.Files), "Go file"))
	return nil
}

func (a *app) status([]string) error {
	cfg, err := server.LoadConfig()
	if err != nil {
		return err
	}
	home, homeErr := cfg.Home()
	build, accepted := "", false
	if homeErr == nil {
		build = server.Build(home)
		_, hash, err := server.EULA(home)
		accepted = err == nil && hash == cfg.AcceptedEULA
	}
	instances, err := server.Instances()
	if err != nil {
		return err
	}
	if a.json {
		if instances == nil {
			instances = []server.Instance{}
		}
		return a.printJSON(map[string]any{"server": home, "build": build, "eulaAccepted": accepted, "projects": instances})
	}
	if homeErr != nil {
		a.printf("server: %v\n", homeErr)
	} else {
		a.printf("server: %s\nbuild: %s\nagreement accepted: %t\n", home, build, accepted)
	}
	for _, in := range instances {
		if in.PID != 0 {
			a.printf("running  %s  pid %d, %d MB\n", in.Root, in.PID, in.MemoryMB)
		} else {
			a.printf("stopped  %s\n", in.Root)
		}
	}
	return nil
}

func (a *app) stop([]string) error {
	instances, err := server.Instances()
	if err != nil {
		return err
	}
	root := ""
	if !a.all {
		if root, err = a.projectRoot(); err != nil {
			return err
		}
	}
	stopped := []string{}
	for _, in := range instances {
		if !a.all && in.Root != root || in.PID == 0 && !a.purge {
			continue
		}
		if err := in.Stop(a.purge); err != nil {
			return fmt.Errorf("%s: %w", in.Root, err)
		}
		stopped = append(stopped, in.Root)
	}
	if a.json {
		return a.printJSON(map[string]any{"stopped": stopped, "purged": a.purge})
	}
	if len(stopped) == 0 {
		a.printf("no server runs\n")
	}
	for _, r := range stopped {
		a.printf("stopped %s%s\n", r, map[bool]string{true: " and deleted its indexes"}[a.purge])
	}
	return nil
}

func (a *app) setup([]string) error {
	cfg, err := server.LoadConfig()
	if err != nil {
		return err
	}
	previous, upgraded := cfg.ServerHome, false
	switch {
	case a.server != "":
		if cfg.ServerHome, err = server.ResolveHome(a.server); err != nil {
			return err
		}
	case !a.acceptEULA:
		// --accept-eula alone never upgrades: it confirms the agreement that the
		// user has read, and a newer server can come with another one.
		if cfg.ServerHome, err = server.InstallLatest(a.ctx, cfg.ServerHome, a.errw); err != nil {
			return err
		}
		upgraded = cfg.ServerHome != previous
		if os.Getenv("GOIDE_SERVER") != "" {
			fmt.Fprintf(a.errw, "goide: warning: GOIDE_SERVER is set and takes precedence over %s\n", cfg.ServerHome)
		}
	}
	home, err := cfg.Home()
	if err != nil {
		return err
	}
	eula, hash, err := server.EULA(home)
	if err != nil {
		return err
	}
	if a.acceptEULA {
		cfg.AcceptedEULA = hash
	}
	path, err := cfg.Save()
	if err != nil {
		return err
	}
	if upgraded {
		a.retireOldServers(cfg.ServerHome)
	}
	accepted := cfg.AcceptedEULA == hash
	if a.json {
		return a.printJSON(map[string]any{"server": home, "build": server.Build(home), "eula": eula, "eulaAccepted": accepted, "config": path, "upgraded": upgraded})
	}
	a.printf("server: %s\nbuild: %s\nconfig: %s\n", home, server.Build(home), path)
	if !accepted {
		return errors.New("read the JetBrains agreement in " + eula + " and then run: goide setup --accept-eula")
	}
	a.printf("agreement accepted: %s\n", eula)
	return nil
}

// retireOldServers stops the warm servers, which still run the previous build,
// and deletes the previous downloads. The upgrade is already complete, so a
// failure is only a warning.
func (a *app) retireOldServers(home string) {
	instances, err := server.Instances()
	if err != nil {
		fmt.Fprintln(a.errw, "goide: warning: cannot stop the old servers:", err)
		return
	}
	for _, in := range instances {
		if in.PID == 0 {
			continue
		}
		fmt.Fprintf(a.errw, "goide: stopping the old server of %s\n", in.Root)
		if err := in.Stop(false); err != nil {
			fmt.Fprintf(a.errw, "goide: warning: cannot stop the old server of %s: %v\n", in.Root, err)
			return
		}
	}
	if err := server.PruneInstalls(a.ctx, home, a.errw); err != nil {
		fmt.Fprintln(a.errw, "goide: warning: cannot delete the old servers:", err)
	}
}
