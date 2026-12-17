// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/ironcore-dev/cloud-hypervisor-provider/api"
	"github.com/ironcore-dev/cloud-hypervisor-provider/internal/controllers"
	"github.com/ironcore-dev/cloud-hypervisor-provider/internal/host"
	"github.com/ironcore-dev/cloud-hypervisor-provider/internal/plugins/volume"
	"github.com/ironcore-dev/cloud-hypervisor-provider/internal/strategy"
	"github.com/ironcore-dev/cloud-hypervisor-provider/internal/vmm"
	apiutils "github.com/ironcore-dev/provider-utils/apiutils/api"
	"github.com/ironcore-dev/provider-utils/eventutils/event"
	"github.com/ironcore-dev/provider-utils/eventutils/recorder"
	ociutils "github.com/ironcore-dev/provider-utils/ociutils/oci"
	hostutils "github.com/ironcore-dev/provider-utils/storeutils/host"
	"github.com/ironcore-dev/provider-utils/storeutils/store"
)

const deleteBound = 30 * time.Second

type noImageCache struct{}

func (noImageCache) Get(context.Context, string) (*ociutils.Image, error) {
	return nil, errors.New("unused")
}
func (noImageCache) AddListener(ociutils.Listener) {}

type reconcileErrors struct {
	mu    sync.Mutex
	count int
	last  string
}

func (r *reconcileErrors) get() (int, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count, r.last
}

type deadVMMEnv struct {
	t      *testing.T
	fakeCH string
	paths  host.Paths
	store  *hostutils.Store[*api.Machine]
	errs   *reconcileErrors
	stop   context.CancelFunc
}

func (e *deadVMMEnv) startProvider() {
	t := e.t
	e.errs = &reconcileErrors{}
	log := funcr.New(func(prefix, args string) {
		if strings.Contains(args, `"failed to reconcile machine"`) && strings.Contains(args, `"machineID"="a"`) {
			e.errs.mu.Lock()
			e.errs.count++
			e.errs.last = args
			e.errs.mu.Unlock()
		}
	}, funcr.Options{})

	events, err := event.NewListWatchSource[*api.Machine](e.store.List, e.store.Watch, event.ListWatchSourceOptions{})
	must(t, err)
	mgr, err := vmm.NewManager(log, e.paths, vmm.ManagerOptions{ChBinaryPath: e.fakeCH})
	must(t, err)
	volumes := volume.NewPluginManager()
	must(t, volumes.InitPlugins(e.paths, nil))
	rec := recorder.NewEventStore(log, recorder.EventStoreOptions{})
	r, err := controllers.NewMachineReconciler(log, e.store, events, rec, mgr, volumes, testNetworkInterfacePlugin{},
		controllers.MachineReconcilerOptions{Paths: e.paths, ImageCache: noImageCache{}})
	must(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	e.stop = cancel
	go func() { _ = events.Start(ctx) }()
	go func() { _ = r.Start(ctx) }()
}

func (e *deadVMMEnv) createRunning(id string) int {
	t := e.t
	_, err := e.store.Create(context.Background(), &api.Machine{
		Metadata: apiutils.Metadata{ID: id},
		Spec:     api.MachineSpec{Power: api.PowerStatePowerOn, Cpu: 1, MemoryBytes: 512 << 20},
	})
	must(t, err)
	var pid int
	waitFor(t, 15*time.Second, "machine "+id+" running", func() bool {
		m, err := e.store.Get(context.Background(), id)
		if err != nil || m.Status.State != api.MachineStateRunning {
			return false
		}
		pid = e.pid(id)
		return pid > 0 && e.pingable(id)
	})
	return pid
}

func (e *deadVMMEnv) pid(id string) int {
	data, err := os.ReadFile(e.paths.MachineChPidFile(id))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid
}

func (e *deadVMMEnv) pingable(id string) bool {
	c, err := vmm.NewUnixSocketClient(e.paths.MachineChSocket(id))
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = c.GetVmmPing(ctx)
	return err == nil
}

func (e *deadVMMEnv) machineState(id string) string {
	m, err := e.store.Get(context.Background(), id)
	if errors.Is(err, store.ErrNotFound) {
		return "store=gone"
	}
	sock := "absent"
	if fi, err := os.Lstat(e.paths.MachineChSocket(id)); err == nil {
		sock = fi.Mode().String()
	}
	_, dirErr := os.Stat(e.paths.MachineDir(id))
	return fmt.Sprintf("deletedAt=%v finalizer=%v socket=%s dirExists=%v pidfile=%d",
		m.DeletedAt != nil, slices.Contains(m.Finalizers, controllers.MachineFinalizer), sock, dirErr == nil, e.pid(id))
}

func TestDeadVMMDeletion(t *testing.T) {
	fakeCH := filepath.Join(t.TempDir(), "fakech")
	if out, err := exec.Command("go", "build", "-o", fakeCH, "./testdata/fakech").CombinedOutput(); err != nil {
		t.Fatalf("build fakech: %v\n%s", err, out)
	}

	for _, tc := range []struct {
		name   string
		before func(e *deadVMMEnv, pidA int)
	}{
		{"A_stale_socket", func(e *deadVMMEnv, pidA int) {
			killAndWait(t, pidA)
		}},
		{"B_absent_socket", func(e *deadVMMEnv, pidA int) {
			killAndWait(t, pidA)
			must(t, os.Remove(e.paths.MachineChSocket("a")))
		}},
		{"C_restart_after_death", func(e *deadVMMEnv, pidA int) {
			killAndWait(t, pidA)
			e.stop()
			e.startProvider()
		}},
		{"C2_restart_after_death_absent_socket", func(e *deadVMMEnv, pidA int) {
			killAndWait(t, pidA)
			must(t, os.Remove(e.paths.MachineChSocket("a")))
			e.stop()
			e.startProvider()
		}},
		{"D_hung_vmm", func(e *deadVMMEnv, pidA int) {
			must(t, syscall.Kill(pidA, syscall.SIGSTOP))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Short root: unix socket paths are limited to ~104 bytes on darwin.
			root, err := os.MkdirTemp("", "dv")
			must(t, err)
			paths, err := host.PathsAt(root)
			must(t, err)
			st, err := hostutils.NewStore[*api.Machine](hostutils.Options[*api.Machine]{
				Dir:            filepath.Join(root, "store"),
				NewFunc:        func() *api.Machine { return &api.Machine{} },
				CreateStrategy: strategy.MachineStrategy,
			})
			must(t, err)

			e := &deadVMMEnv{t: t, fakeCH: fakeCH, paths: paths, store: st}
			e.startProvider()

			pidA := e.createRunning("a")
			pidB := e.createRunning("b")
			t.Cleanup(func() {
				e.stop()
				for _, pid := range []int{pidA, pidB, e.pid("c")} {
					if pid > 0 {
						_ = syscall.Kill(-pid, syscall.SIGCONT)
						_ = syscall.Kill(-pid, syscall.SIGKILL)
					}
				}
				_ = os.RemoveAll(root)
			})
			t.Logf("pid a=%d b=%d", pidA, pidB)

			tc.before(e, pidA)
			t.Logf("before delete: a %s", e.machineState("a"))

			must(t, st.Delete(context.Background(), "a"))
			start := time.Now()
			deleted := poll(deleteBound, func() bool {
				_, err := st.Get(context.Background(), "a")
				return errors.Is(err, store.ErrNotFound)
			})
			n, last := e.errs.get()
			if deleted {
				t.Logf("a deleted after %s, reconcile errors=%d", time.Since(start).Round(time.Millisecond), n)
				if _, err := os.Stat(paths.MachineDir("a")); !os.IsNotExist(err) {
					t.Errorf("machine dir of a not removed: %v", err)
				}
				if processAlive(pidA) {
					t.Errorf("cloud-hypervisor of a (pid %d) still alive", pidA)
				}
			} else {
				t.Errorf("a not deleted within %s: %s; reconcile errors=%d; last=%s",
					deleteBound, e.machineState("a"), n, last)
			}

			if e.pid("b") != pidB || !processAlive(pidB) || !e.pingable("b") {
				t.Errorf("control machine b changed: pid %d->%d alive=%v pingable=%v",
					pidB, e.pid("b"), processAlive(pidB), e.pingable("b"))
			}
			if _, err := st.Get(context.Background(), "b"); err != nil {
				t.Errorf("control machine b store entry: %v", err)
			}

			if deleted {
				e.createRunning("c")
			}
		})
	}
}

func killAndWait(t *testing.T, pid int) {
	must(t, syscall.Kill(pid, syscall.SIGKILL))
	waitFor(t, 5*time.Second, "pid exit", func() bool { return !processAlive(pid) })
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func poll(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return cond()
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	if !poll(timeout, cond) {
		t.Fatalf("timed out waiting for %s", what)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
