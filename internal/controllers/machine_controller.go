// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/go-logr/logr"
	"github.com/ironcore-dev/cloud-hypervisor-provider/api"
	"github.com/ironcore-dev/cloud-hypervisor-provider/internal/host"
	"github.com/ironcore-dev/cloud-hypervisor-provider/internal/plugins/networkinterface"
	"github.com/ironcore-dev/cloud-hypervisor-provider/internal/plugins/volume"
	"github.com/ironcore-dev/cloud-hypervisor-provider/internal/raw"
	"github.com/ironcore-dev/cloud-hypervisor-provider/internal/vmm"
	"github.com/ironcore-dev/provider-utils/eventutils/event"
	"github.com/ironcore-dev/provider-utils/eventutils/recorder"
	ociutils "github.com/ironcore-dev/provider-utils/ociutils/oci"
	"github.com/ironcore-dev/provider-utils/storeutils/store"
	"github.com/ironcore-dev/provider-utils/storeutils/utils"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
)

const (
	MachineFinalizer = "machine"
)

type MachineReconcilerOptions struct {
	ImageCache ociutils.Cache
	Raw        raw.Raw

	Paths host.Paths
}

func NewMachineReconciler(
	log logr.Logger,
	machines store.Store[*api.Machine],
	machineEvents event.Source[*api.Machine],
	eventRecorder recorder.EventRecorder,
	vmm *vmm.Manager,
	volumePluginManager *volume.PluginManager,
	nicPlugin networkinterface.Plugin,
	opts MachineReconcilerOptions,
) (*MachineReconciler, error) {
	if machines == nil {
		return nil, fmt.Errorf("must specify machine store")
	}

	if machineEvents == nil {
		return nil, fmt.Errorf("must specify machine events")
	}

	return &MachineReconciler{
		log: log,
		queue: workqueue.NewTypedRateLimitingQueue[string](
			workqueue.DefaultTypedControllerRateLimiter[string](),
		),
		machines:               machines,
		machineEvents:          machineEvents,
		eventRecorder:          eventRecorder,
		imageCache:             opts.ImageCache,
		raw:                    opts.Raw,
		paths:                  opts.Paths,
		vmm:                    vmm,
		VolumePluginManager:    volumePluginManager,
		networkInterfacePlugin: nicPlugin,
	}, nil
}

type MachineReconciler struct {
	log   logr.Logger
	queue workqueue.TypedRateLimitingInterface[string]

	imageCache ociutils.Cache
	raw        raw.Raw

	paths host.Paths

	vmm *vmm.Manager

	VolumePluginManager    *volume.PluginManager
	networkInterfacePlugin networkinterface.Plugin

	machines      store.Store[*api.Machine]
	machineEvents event.Source[*api.Machine]

	eventRecorder recorder.EventRecorder
}

func (r *MachineReconciler) Start(ctx context.Context) error {
	log := r.log

	// TODO make configurable
	workerSize := 15

	r.imageCache.AddListener(ociutils.ListenerFuncs{
		HandlePullDoneFunc: func(evt ociutils.PullDoneEvent) {
			machines, err := r.machines.List(ctx)
			if err != nil {
				log.Error(err, "failed to list machine")
				return
			}

			for _, machine := range machines {
				if api.IsImageReferenced(machine, evt.Ref) {
					r.eventRecorder.Eventf(machine.Metadata, corev1.EventTypeNormal, "ImagePullSucceeded", "ImagePull", "Pulled image %s", evt.Ref)
					log.V(1).Info("Image pulled: Requeue machines", "Image", evt.Ref, "Machine", machine.ID)
					r.queue.Add(machine.ID)
				}
			}
		},
	})

	machineEventHandlerRegistration, err := r.machineEvents.AddHandler(
		event.HandlerFunc[*api.Machine](func(evt event.Event[*api.Machine]) {
			log.V(2).Info("Machine event received", "type", evt.Type, "id", evt.Object.ID)
			r.queue.Add(evt.Object.ID)
		}))
	if err != nil {
		return err
	}
	defer func() {
		if err = r.machineEvents.RemoveHandler(machineEventHandlerRegistration); err != nil {
			log.Error(err, "failed to remove machine event handler")
		}
	}()

	var wg sync.WaitGroup
	go func() {
		<-ctx.Done()
		r.queue.ShutDown()
	}()

	for i := 0; i < workerSize; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r.processNextWorkItem(ctx, log) {
			}
		}()
	}

	wg.Wait()
	return nil
}

func (r *MachineReconciler) processNextWorkItem(ctx context.Context, log logr.Logger) bool {
	id, shutdown := r.queue.Get()
	if shutdown {
		return false
	}
	defer r.queue.Done(id)

	log = log.WithValues("machineID", id)
	ctx = logr.NewContext(ctx, log)

	if err := r.reconcileMachine(ctx, id); err != nil {
		log.Error(err, "failed to reconcile machine")
		r.queue.AddRateLimited(id)
		return true
	}

	r.queue.Forget(id)
	return true
}

func (r *MachineReconciler) getMachineState(
	ctx context.Context, machine *api.Machine,
) (vmm.VMState, error) {
	vm, err := r.vmm.Status(ctx, machine.ID)
	if err != nil {
		if errors.Is(err, vmm.ErrVmNotCreated) || errors.Is(err, vmm.ErrNotFound) || errors.Is(err, vmm.ErrBrokenSocket) {
			return vmm.VMStateShutoff, nil
		}
		return vmm.VMStateShutoff, err
	}
	return vm.State, nil
}

func getVolumeStatus(volumes []api.VolumeStatus, name string) api.VolumeStatus {
	for _, vol := range volumes {
		if vol.Name == name {
			return vol
		}
	}
	return api.VolumeStatus{
		Name:  name,
		State: api.VolumeStatePending,
	}
}

func getNICStatus(nics []api.NetworkInterfaceStatus, name string) api.NetworkInterfaceStatus {
	for _, nic := range nics {
		if nic.Name == name {
			return nic
		}
	}
	return api.NetworkInterfaceStatus{
		Name:  name,
		State: api.NetworkInterfaceStatePending,
	}
}

func (r *MachineReconciler) deleteMachine(ctx context.Context, log logr.Logger, machine *api.Machine) error {
	// Deletion must not depend on cloud-hypervisor answering: Delete terminates it regardless.
	stateCtx, cancel := context.WithTimeout(ctx, vmm.APITimeout)
	state, err := r.getMachineState(stateCtx, machine)
	cancel()
	if err != nil {
		log.V(1).Info("Failed to get machine state, terminating cloud-hypervisor", "error", err.Error())
	}
	log.V(1).Info("Got Machine state", "state", state)

	if state == vmm.VMStateRunning {
		log.V(1).Info("Power machine off")
		stopCtx, cancel := context.WithTimeout(ctx, vmm.APITimeout)
		err := r.vmm.Stop(stopCtx, machine.ID)
		cancel()
		if err != nil {
			log.V(1).Info("Failed to power off machine, terminating cloud-hypervisor", "error", err.Error())
		}
	}

	log.V(1).Info("Delete machine and terminate cloud-hypervisor")
	if err := r.vmm.Delete(ctx, machine.ID); err != nil {
		if !errors.Is(err, vmm.ErrNotFound) {
			return fmt.Errorf("failed to delete machine: %w", err)
		}
	}

	log.V(1).Info("Delete volumes")
	for _, vol := range machine.Spec.Volumes {
		plugin, err := r.VolumePluginManager.FindPluginBySpec(vol)
		if err != nil {
			return fmt.Errorf("failed to find plugin: %w", err)
		}

		log.V(2).Info("Delete volume", "name", vol.Name, "plugin", plugin.Name())
		if err := plugin.Delete(ctx, vol, machine.ID); err != nil {
			return fmt.Errorf("failed to delete volume %s: %w", vol.Name, err)
		}
	}

	log.V(1).Info("Delete NICs")
	for _, nic := range machine.Spec.NetworkInterfaces {
		log.V(2).Info("Delete NIC", "name", nic.Name)
		if err := r.networkInterfacePlugin.Delete(ctx, networkinterface.ToPluginSpec(nic, ""), machine.ID); err != nil {
			return fmt.Errorf("failed to delete nic %s: %w", nic.Name, err)
		}
	}

	if err := os.RemoveAll(r.paths.MachineDir(machine.ID)); err != nil {
		return fmt.Errorf("failed to remove machine directory: %w", err)
	}
	log.V(1).Info("Removed machine directory")

	machine.Finalizers = utils.DeleteSliceElement(machine.Finalizers, MachineFinalizer)
	if _, err := r.machines.Update(ctx, machine); store.IgnoreErrNotFound(err) != nil {
		return fmt.Errorf("failed to update machine metadata: %w", err)
	}

	log.V(1).Info("Removed Finalizer. Deletion completed")

	return nil
}

func (r *MachineReconciler) reconcileVolumes(ctx context.Context, log logr.Logger, machine *api.Machine) error {
	var updatedVolumeStatus []api.VolumeStatus
	var updatedVolumeSpec []*api.VolumeSpec

	for _, vol := range machine.Spec.Volumes {

		plugin, err := r.VolumePluginManager.FindPluginBySpec(vol)
		if err != nil {
			return fmt.Errorf("failed to find plugin: %w", err)
		}

		log.V(2).Info("Reconcile volume", "name", vol.Name, "plugin", plugin.Name())

		status := getVolumeStatus(machine.Status.VolumeStatus, vol.Name)
		if vol.DeletedAt != nil {
			if status.State != api.VolumeStateAttached {
				log.V(2).Info("Delete not attached volume", "name", vol.Name)
				if err := plugin.Delete(ctx, vol, machine.ID); err != nil {
					return fmt.Errorf("failed to delete volume %s: %w", vol.Name, err)
				}
				continue
			}
			log.V(2).Info("Volume attached but deletion timestamp set", "name", vol.Name)
		}

		appliedVolume, err := plugin.Apply(ctx, vol, machine.ID)
		if err != nil {
			return fmt.Errorf("failed to apply volume: %w", err)
		}
		if status.State == api.VolumeStateAttached {
			appliedVolume.State = status.State
		}
		updatedVolumeSpec = append(updatedVolumeSpec, vol)
		updatedVolumeStatus = append(updatedVolumeStatus, *appliedVolume)
		log.V(2).Info("Volume reconciled", "name", vol.Name)
	}

	machine.Spec.Volumes = updatedVolumeSpec
	machine.Status.VolumeStatus = updatedVolumeStatus

	if _, err := r.machines.Update(ctx, machine); err != nil {
		return fmt.Errorf("failed to update machine status: %w", err)
	}

	return nil
}

func (r *MachineReconciler) reconcileNics(ctx context.Context, log logr.Logger, machine *api.Machine) error {
	var updatedNICStatus []api.NetworkInterfaceStatus
	var updatedNICSpec []*api.NetworkInterfaceSpec

	plugin := r.networkInterfacePlugin
	hostname := ""
	if machine.Spec.GuestConfig != nil {
		hostname = machine.Spec.GuestConfig.HostName
	}
	for _, nic := range machine.Spec.NetworkInterfaces {

		log.V(2).Info("Reconcile NIC", "name", nic.Name, "plugin", plugin.Name())

		status := getNICStatus(machine.Status.NetworkInterfaceStatus, nic.Name)

		if nic.DeletedAt != nil {
			if status.State != api.NetworkInterfaceStateAttached {
				log.V(2).Info("Delete detached  NIC", "name", nic.Name)
				if err := plugin.Delete(ctx, networkinterface.ToPluginSpec(nic, hostname), machine.ID); err != nil {
					return fmt.Errorf("failed to delete NIC %s: %w", nic.Name, err)
				}
				continue
			}
			log.V(2).Info("NIC attached but deletion timestamp set", "name", nic.Name)
		}

		appliedPluginNIC, err := plugin.Apply(ctx, networkinterface.ToPluginSpec(nic, hostname), machine.ID)
		if err != nil {
			return fmt.Errorf("failed to apply NIC: %w", err)
		}
		appliedNIC, err := networkinterface.FromPluginStatus(nic.Name, appliedPluginNIC)
		if err != nil {
			return fmt.Errorf("failed to convert applied NIC status: %w", err)
		}
		if status.State == api.NetworkInterfaceStateAttached {
			appliedNIC.State = status.State
		}
		updatedNICSpec = append(updatedNICSpec, nic)
		updatedNICStatus = append(updatedNICStatus, *appliedNIC)
		log.V(2).Info("NIC reconciled", "name", nic.Name)
	}

	machine.Spec.NetworkInterfaces = updatedNICSpec
	machine.Status.NetworkInterfaceStatus = updatedNICStatus

	if _, err := r.machines.Update(ctx, machine); err != nil {
		return fmt.Errorf("failed to update machine status: %w", err)
	}

	return nil
}

// nolint: dupl
func (r *MachineReconciler) attachDetachDisks(
	ctx context.Context,
	log logr.Logger,
	machine *api.Machine,
	vmStatus *vmm.VMStatus,
) error {
	currentDevices := sets.New[string](vmStatus.Disks...)

	var updatedVolumeStatus []api.VolumeStatus
	for _, vol := range machine.Spec.Volumes {
		status := getVolumeStatus(machine.Status.VolumeStatus, vol.Name)

		if vol.DeletedAt == nil {
			if !currentDevices.Has(status.Handle) {
				if status.State != api.VolumeStatePrepared {
					log.V(1).Info("Skip disk attachment: not prepared", "disk", vol.Name)
					continue
				}
				if err := r.vmm.AttachDisk(ctx, machine.ID, ptr.To(status)); err != nil {
					return fmt.Errorf("failed to add disk %s: %w", vol.Name, err)
				}

				log.V(1).Info("Added disk", "disk", vol.Name)
			}
			status.State = api.VolumeStateAttached
			updatedVolumeStatus = append(updatedVolumeStatus, status)
		} else {
			if currentDevices.Has(status.Handle) {
				if err := r.vmm.DetachDisk(ctx, machine.ID, status.Handle); err != nil {
					return fmt.Errorf("failed to remove disk %s: %w", vol.Name, err)
				}
				log.V(1).Info("Removed disk", "disk", vol.Name)

				plugin, err := r.VolumePluginManager.FindPluginBySpec(vol)
				if err != nil {
					return fmt.Errorf("failed to find plugin for volume %s: %w", vol.Name, err)
				}
				if err := plugin.Delete(ctx, vol, machine.ID); err != nil {
					return fmt.Errorf("failed to cleanup volume %s: %w", vol.Name, err)
				}
				log.V(1).Info("Cleaned up volume", "disk", vol.Name)
				continue
			}

			log.V(1).Info("Disk not present: Update status", "disk", vol.Name)
			status.State = api.VolumeStatePrepared
			updatedVolumeStatus = append(updatedVolumeStatus, status)
		}
	}

	machine.Status.VolumeStatus = updatedVolumeStatus
	if _, err := r.machines.Update(ctx, machine); err != nil {
		return fmt.Errorf("failed to update machine status: %w", err)
	}

	return nil
}

// nolint: dupl
func (r *MachineReconciler) attachDetachNICs(
	ctx context.Context,
	log logr.Logger,
	machine *api.Machine,
	vmStatus *vmm.VMStatus,
) error {
	currentDevices := sets.New[string](vmStatus.NetworkInterfaces...)

	var updatedNICStatus []api.NetworkInterfaceStatus
	for _, nic := range machine.Spec.NetworkInterfaces {
		status := getNICStatus(machine.Status.NetworkInterfaceStatus, nic.Name)

		if nic.DeletedAt == nil {
			if !currentDevices.Has(status.Name) {
				if status.State != api.NetworkInterfaceStatePrepared {
					log.V(1).Info("Skip NIC attachment: not prepared", "nic", nic.Name)
					continue
				}

				if err := r.vmm.AttachNetworkInterface(ctx, machine.ID, ptr.To(status)); err != nil {
					return fmt.Errorf("failed to add nic %s: %w", nic.Name, err)
				}

				log.V(1).Info("Added NIC", "nic", nic.Name)
			}
			status.State = api.NetworkInterfaceStateAttached
			updatedNICStatus = append(updatedNICStatus, status)
		} else {
			if currentDevices.Has(status.Name) {
				if err := r.vmm.DetachNetworkInterface(ctx, machine.ID, nic.Name); err != nil {
					return fmt.Errorf("failed to remove NIC %s: %w", status.Name, err)
				}
				log.V(1).Info("Removed NIC", "nic", status.Name)

				updatedNICStatus = append(updatedNICStatus, status)
				r.queue.Add(machine.ID)
				continue
			}

			log.V(1).Info("NIC not present: Update status", "nic", nic.Name)
			status.State = api.NetworkInterfaceStatePrepared
			updatedNICStatus = append(updatedNICStatus, status)
		}
	}

	machine.Status.NetworkInterfaceStatus = updatedNICStatus
	if _, err := r.machines.Update(ctx, machine); err != nil {
		return fmt.Errorf("failed to update machine status: %w", err)
	}

	return nil
}

// nolint: gocyclo
func (r *MachineReconciler) reconcileMachine(ctx context.Context, id string) error {
	log := logr.FromContextOrDiscard(ctx)

	log.V(1).Info("Reconciling machine", "id", id)
	log.V(2).Info("Getting machine from store", "id", id)
	machine, err := r.machines.Get(ctx, id)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("failed to fetch machine from store: %w", err)
		}

		return nil
	}

	if machine.DeletedAt != nil {
		if err := r.deleteMachine(ctx, log, machine); err != nil {
			return fmt.Errorf("failed to delete machine: %w", err)
		}
		log.V(1).Info("Successfully deleted machine")
		return nil
	}

	if !slices.Contains(machine.Finalizers, MachineFinalizer) {
		machine.Finalizers = append(machine.Finalizers, MachineFinalizer)
		if _, err := r.machines.Update(ctx, machine); err != nil {
			return fmt.Errorf("failed to set finalizers: %w", err)
		}
		return nil
	}

	log.V(2).Info("Making machine directories")
	if err := host.MakeMachineDirs(r.paths, machine.ID); err != nil {
		return fmt.Errorf("error making machine directories: %w", err)
	}
	log.V(2).Info("Successfully made machine directories")

	if bootImage := api.HasBootImage(machine); bootImage != nil {
		log.V(1).Info("Boot image referenced", "image", bootImage)

		_, err := r.imageCache.Get(ctx, *bootImage)
		if err != nil {
			if errors.Is(err, ociutils.ErrImagePulling) {
				log.V(1).Info("Image is pulling, reconcile later")
				r.eventRecorder.Eventf(machine.Metadata, corev1.EventTypeNormal, "PullingImage", "ImagePull", "Pulling image in progress")
				return nil
			}
			return err
		}
		log.V(2).Info("Image is present")
	}

	if err := r.reconcileVolumes(ctx, log, machine); err != nil {
		return fmt.Errorf("failed to reconcile volumes: %w", err)
	}

	if err := r.reconcileNics(ctx, log, machine); err != nil {
		return fmt.Errorf("failed to reconcile nics: %w", err)
	}

	vm, err := r.vmm.Status(ctx, machine.ID)
	if err != nil {
		if !errors.Is(err, vmm.ErrVmNotCreated) && !errors.Is(err, vmm.ErrNotFound) {
			return fmt.Errorf("failed to get vm: %w", err)
		}

		log.V(1).Info("VM not created", "machine", machine.ID)
		if err := r.vmm.Create(ctx, machine); err != nil {
			log.V(1).Info("Failed to create VM", "machine", machine.ID)
			return fmt.Errorf("failed to create VM: %w", err)
		}

		log.V(1).Info("Successfully created VM, requeue", "machine", machine.ID)
		r.queue.Add(machine.ID)
		return nil
	}

	switch machine.Spec.Power {
	case api.PowerStatePowerOn:
		if vm.State != vmm.VMStateRunning {
			if err := r.vmm.Start(ctx, machine.ID); err != nil {
				return fmt.Errorf("failed to power on VM: %w", err)
			}
		}
	case api.PowerStatePowerOff:
		if vm.State == vmm.VMStateRunning {
			if err := r.vmm.Stop(ctx, machine.ID); err != nil {
				return fmt.Errorf("failed to power off VM: %w", err)
			}
		}
	}

	if err := r.attachDetachDisks(ctx, log, machine, vm); err != nil {
		return fmt.Errorf("failed to attach detach disks: %w", err)
	}

	if err := r.attachDetachNICs(ctx, log, machine, vm); err != nil {
		return fmt.Errorf("failed to attach detach nics: %w", err)
	}

	switch machine.Spec.Power {
	case api.PowerStatePowerOn:
		machine.Status.State = api.MachineStateRunning
	case api.PowerStatePowerOff:
		machine.Status.State = api.MachineStateTerminated
	}

	machine, err = r.machines.Update(ctx, machine)
	if err != nil {
		return fmt.Errorf("failed to update machine status: %w", err)
	}

	log.V(1).Info("Reconciled machine successfully ", "machine", machine.ID)
	return nil
}
