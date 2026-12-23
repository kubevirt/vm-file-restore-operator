/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v6/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "kubevirt.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	restorev1alpha1 "kubevirt.io/vm-file-restore-operator/api/v1alpha1"
)

type retryType string

const (
	attachmentRetryType retryType = "attachment"
	sshRetryType        retryType = "ssh"
	cleanupRetryType    retryType = "cleanup"

	// maxAttachmentRetries is the number of polling attempts before declaring volume attachment a failure (~5 minutes).
	maxAttachmentRetries = 60
	// maxSSHRetries is the number of SSH attempts before giving up (~2 minutes).
	maxSSHRetries = 24
	// retryBaseInterval is the base delay between polling attempts (attachment, SSH, hotplug, cleanup).
	retryBaseInterval = 5 * time.Second
	// retryMaxInterval is the upper bound for exponential backoff.
	retryMaxInterval = 20 * time.Second
	// restoreTimeout is the maximum time allowed for the guest-side restore operation.
	restoreTimeout = 10 * time.Minute
	// cleanupDetachTimeout is the maximum time allowed to verify volume detachment.
	cleanupDetachTimeout = time.Minute
)

// getSourceName returns the source name (PVC or snapshot name) from the VMFR spec.
// This is used to generate unique mount paths.
func getSourceName(vmfr *restorev1alpha1.VirtualMachineFileRestore) string {
	if vmfr.Spec.Source.PVC != nil {
		return vmfr.Spec.Source.PVC.Name
	}
	if vmfr.Spec.Source.Snapshot != nil {
		return vmfr.Spec.Source.Snapshot.Name
	}
	// Fallback to VMFR name if no source specified (shouldn't happen with validation)
	return vmfr.Name
}

// phaseHandler is a function signature for phase handlers.
type phaseHandler func(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore) (ctrl.Result, error)

// getPhaseHandler returns the appropriate handler for a given phase.
func getPhaseHandler(phase restorev1alpha1.RestorePhase) phaseHandler {
	switch phase {
	case restorev1alpha1.RestorePhaseNew, "":
		return handleInitPhase
	case restorev1alpha1.RestorePhaseInit:
		return handleInitPhase
	case restorev1alpha1.RestorePhaseHotplugging:
		return handleHotpluggingPhase
	case restorev1alpha1.RestorePhaseWaitingForAttachment:
		return handleWaitingForAttachmentPhase
	case restorev1alpha1.RestorePhaseSSHConnecting:
		return handleSSHConnectingPhase
	case restorev1alpha1.RestorePhaseRestoring:
		return handleRestoringPhase
	case restorev1alpha1.RestorePhaseVolumeReady:
		return handleVolumeReadyPhase
	case restorev1alpha1.RestorePhaseCleanup:
		return handleCleanupPhase
	default:
		return nil
	}
}

// transitionPhase transitions the restore to a new phase.
func transitionPhase(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore, newPhase restorev1alpha1.RestorePhase, message string) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	oldPhase := vmfr.Status.Phase

	// Create a copy for status update to avoid modifying in-memory object on failure
	patch := client.MergeFrom(vmfr.DeepCopy())

	vmfr.Status.Phase = newPhase

	// Set StartTime if transitioning from New
	if oldPhase == "" || oldPhase == restorev1alpha1.RestorePhaseNew {
		now := metav1.Now()
		vmfr.Status.StartTime = &now
	}

	// Set CompletionTime if terminal phase
	terminalPhase := newPhase == restorev1alpha1.RestorePhaseSucceeded || newPhase == restorev1alpha1.RestorePhaseFailed
	if terminalPhase {
		now := metav1.Now()
		vmfr.Status.CompletionTime = &now
	}

	// Use Status().Patch instead of Update for better conflict handling
	if err := r.Status().Patch(ctx, vmfr, patch); err != nil {
		logger.Error(err, "Failed to update status during phase transition",
			"oldPhase", oldPhase,
			"newPhase", newPhase)
		return ctrl.Result{}, err
	}

	// Log transition
	logger.Info("Phase transition",
		"oldPhase", oldPhase,
		"newPhase", newPhase,
		"message", message)

	// Record event
	eventType := corev1.EventTypeNormal
	if newPhase == restorev1alpha1.RestorePhaseFailed {
		eventType = corev1.EventTypeWarning
	}
	r.Recorder.Event(vmfr, eventType, string(newPhase), message)

	if terminalPhase {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: restoreProgressDelay}, nil
}

// incrementRetryAndRequeue increments a retry counter annotation, updates the last-check
// timestamp, and requeues with exponential backoff — all in a single API patch.
// retryType must be one of the retry type constants above.
//
//nolint:unparam // baseDelay is kept as parameter for future flexibility
func incrementRetryAndRequeue(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore, retryKind retryType, baseDelay time.Duration) (ctrl.Result, error) {
	patch := client.MergeFrom(vmfr.DeepCopy())

	var counterKey, timeKey string
	switch retryKind {
	case attachmentRetryType:
		counterKey = annotationAttachmentRetries
		timeKey = annotationLastAttachmentCheck
	case sshRetryType:
		counterKey = annotationSSHRetries
		timeKey = annotationLastSSHCheck
	case cleanupRetryType:
		counterKey = annotationCleanupRetries
		timeKey = annotationLastCleanupCheck
	default:
		return ctrl.Result{}, fmt.Errorf("unknown retryType %q", retryKind)
	}
	retries := getAnnotationInt32(vmfr, counterKey) + 1
	setAnnotationInt32(vmfr, counterKey, retries)
	now := time.Now()
	setAnnotationTime(vmfr, timeKey, now)
	if retryKind == cleanupRetryType && getAnnotationTime(vmfr, annotationCleanupDetachStart) == nil {
		setAnnotationTime(vmfr, annotationCleanupDetachStart, now)
	}

	if err := r.Patch(ctx, vmfr, patch); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to increment %s retry counter: %w", retryKind, err)
	}

	if retryKind == cleanupRetryType {
		return ctrl.Result{RequeueAfter: cleanupRequeueDelay(vmfr, now, baseDelay)}, nil
	}

	// Use exponential backoff with cap (issue #21)
	delay := baseDelay

	// Double delay every 5 retries, capped at retryMaxInterval
	if retries >= 5 && retries < 10 {
		delay = baseDelay * 2
	} else if retries >= 10 {
		delay = min(baseDelay*4, retryMaxInterval)
	}

	return ctrl.Result{RequeueAfter: delay}, nil
}

func cleanupRequeueDelay(vmfr *restorev1alpha1.VirtualMachineFileRestore, now time.Time, baseDelay time.Duration) time.Duration {
	if detachStart := getAnnotationTimeAt(vmfr, annotationCleanupDetachStart, now); detachStart != nil {
		remaining := detachStart.Add(cleanupDetachTimeout).Sub(now)
		if remaining > 0 && remaining < baseDelay {
			return remaining
		}
	}
	return baseDelay
}

// preserveRestoredFilesCount fetches the latest API object and copies RestoredFilesCount
// into vmfr when vmfr's count is nil. Merge patches during Cleanup requeues can leave a
// stale in-memory copy without the count. Returns a retryable TransientError when the API
// read fails. Uses APIReader when configured; otherwise falls back to the cached client.
func preserveRestoredFilesCount(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore) error {
	logger := log.FromContext(ctx)
	if vmfr.Status.RestoredFilesCount != nil {
		return nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
		logger.Info("APIReader not configured; using cached client to preserve restoredFilesCount")
	}
	latest := &restorev1alpha1.VirtualMachineFileRestore{}
	key := client.ObjectKeyFromObject(vmfr)
	if err := reader.Get(ctx, key, latest); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		logger.Error(err, "preserveRestoredFilesCount: failed to fetch latest resource", "key", key)
		return NewTransientError(fmt.Sprintf("preserveRestoredFilesCount: failed to fetch latest VirtualMachineFileRestore %s: %v", key, err))
	}
	copyRestoredFilesCountIfMissing(vmfr, latest)
	return nil
}

// copyRestoredFilesCountIfMissing copies RestoredFilesCount from src to dst when dst's count is nil.
// Copies the pointed-to value to avoid pointer aliasing with the API object.
func copyRestoredFilesCountIfMissing(dst, src *restorev1alpha1.VirtualMachineFileRestore) {
	if dst.Status.RestoredFilesCount != nil {
		return
	}
	if src.Status.RestoredFilesCount != nil {
		count := *src.Status.RestoredFilesCount
		dst.Status.RestoredFilesCount = &count
	}
}

// skipRestoringIfPhaseAdvanced checks the uncached API phase before SSH restore.
// Returns true when a stale reconcile should not re-run the restore command.
func skipRestoringIfPhaseAdvanced(
	ctx context.Context,
	r *VirtualMachineFileRestoreReconciler,
	vmfr *restorev1alpha1.VirtualMachineFileRestore,
) (bool, error) {
	logger := log.FromContext(ctx)
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
		logger.Info("APIReader not configured; using cached client to check restore phase")
	}
	latest := &restorev1alpha1.VirtualMachineFileRestore{}
	key := client.ObjectKeyFromObject(vmfr)
	if err := reader.Get(ctx, key, latest); err != nil {
		if errors.IsNotFound(err) {
			return true, nil
		}
		logger.Error(err, "Failed to fetch latest VirtualMachineFileRestore before restore command", "key", key)
		return false, NewTransientError(fmt.Sprintf("failed to fetch latest VirtualMachineFileRestore %s before restore command: %v", key, err))
	}
	if latest.Status.Phase == restorev1alpha1.RestorePhaseRestoring {
		if latest.Status.RestoredFilesCount != nil {
			logger.Info(
				"Restore command already completed; finishing cleanup transition",
				"cachedPhase", vmfr.Status.Phase,
				"filesRestored", *latest.Status.RestoredFilesCount,
			)
			if err := completeRestoringCleanupFromPersistedCount(ctx, r, vmfr, latest); err != nil {
				logger.Error(err, "Failed to complete cleanup transition from persisted file count")
				return false, err
			}
			return true, nil
		}
		return false, nil
	}
	logger.Info(
		"Skipping restore command; API phase already advanced",
		"cachedPhase", vmfr.Status.Phase,
		"apiPhase", latest.Status.Phase,
	)
	return true, nil
}

// completeRestoringCleanupFromPersistedCount patches phase to Cleanup when a prior reconcile
// persisted restoredFilesCount but the phase transition patch failed.
func completeRestoringCleanupFromPersistedCount(
	ctx context.Context,
	r *VirtualMachineFileRestoreReconciler,
	vmfr *restorev1alpha1.VirtualMachineFileRestore,
	latest *restorev1alpha1.VirtualMachineFileRestore,
) error {
	count := *latest.Status.RestoredFilesCount
	patch := client.MergeFrom(vmfr.DeepCopy())
	vmfr.Status.RestoredFilesCount = &count
	vmfr.Status.Phase = restorev1alpha1.RestorePhaseCleanup
	if err := r.Status().Patch(ctx, vmfr, patch); err != nil {
		return err
	}
	eventMsg := fmt.Sprintf("Restored %d files, cleaning up", count)
	r.Recorder.Event(vmfr, corev1.EventTypeNormal, string(restorev1alpha1.RestorePhaseCleanup), eventMsg)
	return nil
}

// failRestore transitions the restore to Failed phase with error details.
func failRestore(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore, err error, detail string) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Create a copy for status update to avoid modifying in-memory object on failure
	patch := client.MergeFrom(vmfr.DeepCopy())

	// Set Phase to Failed
	vmfr.Status.Phase = restorev1alpha1.RestorePhaseFailed

	// Set ErrorMessage
	vmfr.Status.ErrorMessage = err.Error()

	// Set CompletionTime
	now := metav1.Now()
	vmfr.Status.CompletionTime = &now

	// Add condition
	condition := metav1.Condition{
		Type:               "RestoreCompleted",
		Status:             metav1.ConditionFalse,
		ObservedGeneration: vmfr.Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             "RestoreFailed",
		Message:            TruncateOutput(detail, 100),
	}
	setCondition(&vmfr.Status.Conditions, condition)

	// Use Status().Patch instead of Update for better conflict handling
	if updateErr := r.Status().Patch(ctx, vmfr, patch); updateErr != nil {
		logger.Error(updateErr, "Failed to update status during failure handling")
		return ctrl.Result{}, updateErr
	}

	// Log error
	logger.Error(err, "Restore failed", "detail", detail)

	// Record warning event
	r.Recorder.Event(vmfr, corev1.EventTypeWarning, "RestoreFailed", fmt.Sprintf("%s: %s", err.Error(), TruncateOutput(detail, 100)))

	// Best-effort cleanup
	if cleanupErr := r.cleanup(ctx, vmfr); cleanupErr != nil {
		logger.Error(cleanupErr, "Cleanup failed during failure handling, ignoring")
	}

	return ctrl.Result{}, nil
}

func restoreSuccessMessage(vmfr *restorev1alpha1.VirtualMachineFileRestore) string {
	if vmfr.Status.RestoredFilesCount != nil {
		return fmt.Sprintf("Restore completed successfully (%d files)", *vmfr.Status.RestoredFilesCount)
	}
	return "Restore completed successfully"
}

// handleInitPhase validates the target VM and source, detects OS, and transitions to Hotplugging.
func handleInitPhase(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Validate exactly one source is specified (issue #3)
	sourceCount := 0
	if vmfr.Spec.Source.PVC != nil {
		sourceCount++
	}
	if vmfr.Spec.Source.Snapshot != nil {
		sourceCount++
	}
	if vmfr.Spec.Source.Remote != nil {
		sourceCount++
	}
	if sourceCount == 0 {
		return failRestore(ctx, r, vmfr, fmt.Errorf("no source specified"), "must specify exactly one of pvc, snapshot, or remote")
	}
	if sourceCount > 1 {
		return failRestore(ctx, r, vmfr, fmt.Errorf("multiple sources specified"), "must specify exactly one of pvc, snapshot, or remote")
	}

	// Get target VM
	vm := &v1.VirtualMachine{}
	vmKey := client.ObjectKey{
		Name:      vmfr.Spec.Target.Name,
		Namespace: vmfr.Namespace,
	}
	if err := r.Get(ctx, vmKey, vm); err != nil {
		if errors.IsNotFound(err) {
			return failRestore(ctx, r, vmfr, err, fmt.Sprintf("target VM %s not found", vmfr.Spec.Target.Name))
		}
		return failRestore(ctx, r, vmfr, err, "failed to get target VM")
	}

	// Get VMI to ensure VM is running
	vmi := &v1.VirtualMachineInstance{}
	vmiKey := client.ObjectKey{
		Name:      vmfr.Spec.Target.Name,
		Namespace: vmfr.Namespace,
	}
	if err := r.Get(ctx, vmiKey, vmi); err != nil {
		if errors.IsNotFound(err) {
			return failRestore(ctx, r, vmfr, err, fmt.Sprintf("target VM %s is not running (no VMI found)", vmfr.Spec.Target.Name))
		}
		return failRestore(ctx, r, vmfr, err, "failed to get VMI")
	}

	// Validate source exists
	if vmfr.Spec.Source.PVC != nil {
		pvc := &corev1.PersistentVolumeClaim{}
		pvcNamespace := vmfr.Spec.Source.PVC.Namespace
		if pvcNamespace == "" {
			pvcNamespace = vmfr.Namespace
			logger.Info("PVC namespace not specified, using CR namespace", "namespace", pvcNamespace)
		}
		pvcKey := client.ObjectKey{
			Name:      vmfr.Spec.Source.PVC.Name,
			Namespace: pvcNamespace,
		}
		if err := r.Get(ctx, pvcKey, pvc); err != nil {
			if errors.IsNotFound(err) {
				return failRestore(ctx, r, vmfr, err, fmt.Sprintf("source PVC %s/%s not found", pvcNamespace, vmfr.Spec.Source.PVC.Name))
			}
			return failRestore(ctx, r, vmfr, err, "failed to get source PVC")
		}
	} else if vmfr.Spec.Source.Snapshot != nil {
		snapshot := &snapshotv1.VolumeSnapshot{}
		snapshotNamespace := vmfr.Spec.Source.Snapshot.Namespace
		if snapshotNamespace == "" {
			snapshotNamespace = vmfr.Namespace
		}
		snapshotKey := client.ObjectKey{
			Name:      vmfr.Spec.Source.Snapshot.Name,
			Namespace: snapshotNamespace,
		}
		if err := r.Get(ctx, snapshotKey, snapshot); err != nil {
			if errors.IsNotFound(err) {
				return failRestore(ctx, r, vmfr, err, fmt.Sprintf("source snapshot %s/%s not found", snapshotNamespace, vmfr.Spec.Source.Snapshot.Name))
			}
			return failRestore(ctx, r, vmfr, err, "failed to get source snapshot")
		}
	} else if vmfr.Spec.Source.Remote != nil {
		return failRestore(ctx, r, vmfr, fmt.Errorf("remote sources not supported"), "remote restore source is not yet implemented")
	}

	// Detect guest OS and generate mount path based on source name
	osType := DetectGuestOS(vmi)
	sourceName := getSourceName(vmfr)
	mountPath := getMountPath(vmi, sourceName)
	logger.Info("Detected guest OS", "osType", osType, "mountPath", mountPath, "sourceName", sourceName)

	// Set mount path in status using Patch for consistency (issue #1)
	patch := client.MergeFrom(vmfr.DeepCopy())
	vmfr.Status.MountPath = mountPath
	if err := r.Status().Patch(ctx, vmfr, patch); err != nil {
		logger.Error(err, "Failed to update status with mount path")
		// Reset in-memory state to match persisted state on failure
		vmfr.Status.MountPath = ""
		return ctrl.Result{}, err
	}

	// Transition to Hotplugging phase
	return transitionPhase(ctx, r, vmfr, restorev1alpha1.RestorePhaseHotplugging, "Validation complete, starting volume hotplug")
}

// handleHotpluggingPhase hotplugs the restore volume to the VM and transitions to WaitingForAttachment.
func handleHotpluggingPhase(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Get target VM
	vm := &v1.VirtualMachine{}
	vmKey := client.ObjectKey{
		Name:      vmfr.Spec.Target.Name,
		Namespace: vmfr.Namespace,
	}
	if err := r.Get(ctx, vmKey, vm); err != nil {
		return failRestore(ctx, r, vmfr, err, "failed to get target VM for hotplug")
	}

	// Hotplug the volume
	if err := HotplugVolume(ctx, r.Client, r.APIReader, vmfr, vm); err != nil {
		// Issue #5: Handle transient errors by requeuing instead of failing
		if IsTransient(err) {
			logger.Info("Hotplug encountered transient condition, will retry", "error", err)
			return ctrl.Result{RequeueAfter: retryBaseInterval}, nil
		}
		return failRestore(ctx, r, vmfr, err, "failed to hotplug volume to VM")
	}

	logger.Info("Volume hotplugged to VM", "volumeName", GetVolumeName(vmfr.Name))

	// Record event
	r.Recorder.Event(vmfr, corev1.EventTypeNormal, "VolumeHotplug", "Volume hotplugged to VM")

	// Transition to WaitingForAttachment
	return transitionPhase(ctx, r, vmfr, restorev1alpha1.RestorePhaseWaitingForAttachment, "Volume hotplug initiated, waiting for attachment")
}

// handleWaitingForAttachmentPhase waits for the volume to be attached and bound to the VMI.
func handleWaitingForAttachmentPhase(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Check timeout (issue #6): max 5 minutes (maxAttachmentRetries * 5 seconds)
	if getAnnotationInt32(vmfr, annotationAttachmentRetries) >= maxAttachmentRetries {
		return failRestore(ctx, r, vmfr,
			fmt.Errorf("volume attachment timeout"),
			fmt.Sprintf("volume did not attach after %d attempts (5 minutes)", maxAttachmentRetries))
	}

	// Rate limiting: ensure at least retryBaseInterval between attachment checks
	// to prevent rapid reconciliation loops from external triggers (VMI updates, etc.)
	if lastCheck := getAnnotationTime(vmfr, annotationLastAttachmentCheck); lastCheck != nil {
		timeSinceLastCheck := time.Since(*lastCheck)
		if timeSinceLastCheck < retryBaseInterval {
			remainingWait := retryBaseInterval - timeSinceLastCheck
			logger.Info("Rate limiting attachment check", "remainingWait", remainingWait)
			return ctrl.Result{RequeueAfter: remainingWait}, nil
		}
	}

	// Get VMI
	vmi := &v1.VirtualMachineInstance{}
	vmiKey := client.ObjectKey{
		Name:      vmfr.Spec.Target.Name,
		Namespace: vmfr.Namespace,
	}
	if err := r.Get(ctx, vmiKey, vmi); err != nil {
		return failRestore(ctx, r, vmfr, err, "failed to get VMI")
	}

	// Check volume status
	volumeName := GetVolumeName(vmfr.Name)
	var volumeStatus *v1.VolumeStatus
	for i := range vmi.Status.VolumeStatus {
		if vmi.Status.VolumeStatus[i].Name == volumeName {
			// Copy value instead of taking pointer to slice element to avoid aliasing issues
			vs := vmi.Status.VolumeStatus[i]
			volumeStatus = &vs
			break
		}
	}

	attempt := getAnnotationInt32(vmfr, annotationAttachmentRetries) + 1

	// If volume not found in status, increment retry and requeue
	if volumeStatus == nil {
		logger.Info("Volume not yet in VMI status, requeuing", "volumeName", volumeName, "attempt", attempt)
		return incrementRetryAndRequeue(ctx, r, vmfr, attachmentRetryType, retryBaseInterval)
	}

	// If volume not bound, increment retry and requeue
	if volumeStatus.Phase != v1.VolumeReady {
		logger.Info("Volume not yet bound", "volumeName", volumeName, "phase", volumeStatus.Phase, "attempt", attempt)
		return incrementRetryAndRequeue(ctx, r, vmfr, attachmentRetryType, retryBaseInterval)
	}

	// If volume bound but no target, increment retry and requeue
	if volumeStatus.Target == "" {
		logger.Info("Volume bound but target not set", "volumeName", volumeName, "attempt", attempt)
		return incrementRetryAndRequeue(ctx, r, vmfr, attachmentRetryType, retryBaseInterval)
	}

	// Verify it's actually a hotplug volume
	if volumeStatus.HotplugVolume == nil {
		return failRestore(ctx, r, vmfr, fmt.Errorf("volume is not a hotplug volume"),
			fmt.Sprintf("Volume %s exists but is not marked as hotplugged", volumeName))
	}

	logger.Info("Volume attached and bound", "volumeName", volumeName, "target", volumeStatus.Target)

	// Clear attachment retry annotations using explicit null-key patch so that concurrent
	// annotations added by other writers are not overwritten.
	if err := deleteAnnotations(ctx, r.Client, vmfr, annotationAttachmentRetries, annotationLastAttachmentCheck); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clear attachment retry annotations: %w", err)
	}

	// Transition to SSHConnecting
	return transitionPhase(ctx, r, vmfr, restorev1alpha1.RestorePhaseSSHConnecting, "Volume attached, establishing SSH connection")
}

// handleSSHConnectingPhase establishes SSH connection and determines next phase.
func handleSSHConnectingPhase(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Check timeout (issue #7): max 2 minutes (maxSSHRetries * 5 seconds)
	if getAnnotationInt32(vmfr, annotationSSHRetries) >= maxSSHRetries {
		return failRestore(ctx, r, vmfr,
			fmt.Errorf("SSH connection timeout"),
			fmt.Sprintf("SSH connection failed after %d attempts (2 minutes)", maxSSHRetries))
	}

	// Rate limiting: ensure at least retryBaseInterval between SSH connection attempts
	// to prevent rapid reconciliation loops from external triggers
	if lastCheck := getAnnotationTime(vmfr, annotationLastSSHCheck); lastCheck != nil {
		timeSinceLastCheck := time.Since(*lastCheck)
		if timeSinceLastCheck < retryBaseInterval {
			remainingWait := retryBaseInterval - timeSinceLastCheck
			logger.Info("Rate limiting SSH check", "remainingWait", remainingWait)
			return ctrl.Result{RequeueAfter: remainingWait}, nil
		}
	}

	// Get VMI
	vmi := &v1.VirtualMachineInstance{}
	vmiKey := client.ObjectKey{
		Name:      vmfr.Spec.Target.Name,
		Namespace: vmfr.Namespace,
	}
	if err := r.Get(ctx, vmiKey, vmi); err != nil {
		return failRestore(ctx, r, vmfr, err, "failed to get VMI")
	}

	// Get IP address (issue #18: log which IP is selected)
	ip, err := GetVMIPAddress(ctx, r.Client, vmi)
	if err != nil {
		return failRestore(ctx, r, vmfr, err, "failed to get VM IP address")
	}

	logger.Info("Got VM IP address", "ip", ip)

	// Get SSH private key from the operator's keypair Secret (uncached, see getSSHPrivateKey).
	privateKey, err := r.getSSHPrivateKey(ctx)
	if err != nil {
		return failRestore(ctx, r, vmfr, err, "failed to get SSH private key")
	}

	// Connect SSH with retry (issue #7)
	sshClient, err := ConnectSSH(ip, privateKey)
	if err != nil {
		result, retryErr := incrementRetryAndRequeue(ctx, r, vmfr, sshRetryType, retryBaseInterval)
		logger.Info("SSH connection failed, will retry", "ip", ip, "error", err, "attempt", getAnnotationInt32(vmfr, annotationSSHRetries))
		return result, retryErr
	}
	defer sshClient.Close() //nolint:errcheck // Closing in defer is idiomatic

	logger.Info("SSH connection established", "ip", ip)

	// Clear SSH retry annotations using explicit null-key patch so that concurrent
	// annotations added by other writers are not overwritten.
	if err := deleteAnnotations(ctx, r.Client, vmfr, annotationSSHRetries, annotationLastSSHCheck); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clear SSH retry annotations: %w", err)
	}

	// Detect OS and mount path (already set in Init, but re-detect for safety)
	osType := DetectGuestOS(vmi)
	sourceName := getSourceName(vmfr)
	mountPath := getMountPath(vmi, sourceName)
	logger.Info("Guest OS detection complete", "osType", osType, "mountPath", mountPath, "sourceName", sourceName)

	// All modes transition to Restoring to mount the volume
	// Manual mode (no sourcePath): script mounts read-only and exits
	// Automatic mode (with sourcePath): script mounts, restores files, unmounts
	if vmfr.Spec.SourcePath == "" {
		logger.Info("Manual restore mode (no sourcePath), transitioning to Restoring for mount-only")
	} else {
		logger.Info("Automatic restore mode, transitioning to Restoring")
	}
	return transitionPhase(ctx, r, vmfr, restorev1alpha1.RestorePhaseRestoring, "SSH connected, starting restore")
}

// handleRestoringPhase executes the restore command via SSH and transitions to Cleanup.
func handleRestoringPhase(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	skip, err := skipRestoringIfPhaseAdvanced(ctx, r, vmfr)
	if err != nil {
		return ctrl.Result{}, err
	}
	if skip {
		return ctrl.Result{}, nil
	}

	// Get VMI
	vmi := &v1.VirtualMachineInstance{}
	vmiKey := client.ObjectKey{
		Name:      vmfr.Spec.Target.Name,
		Namespace: vmfr.Namespace,
	}
	if err := r.Get(ctx, vmiKey, vmi); err != nil {
		return failRestore(ctx, r, vmfr, err, "failed to get VMI")
	}

	// Get IP address
	ip, err := GetVMIPAddress(ctx, r.Client, vmi)
	if err != nil {
		return failRestore(ctx, r, vmfr, err, "failed to get VM IP address")
	}

	// Get SSH private key from the operator's keypair Secret (uncached, see getSSHPrivateKey).
	privateKey, err := r.getSSHPrivateKey(ctx)
	if err != nil {
		return failRestore(ctx, r, vmfr, err, "failed to get SSH private key")
	}

	// Connect SSH
	sshClient, err := ConnectSSH(ip, privateKey)
	if err != nil {
		return failRestore(ctx, r, vmfr, err, fmt.Sprintf("failed to establish SSH connection to %s", ip))
	}
	defer sshClient.Close() //nolint:errcheck // Closing in defer is idiomatic

	// Build restore command
	osType := DetectGuestOS(vmi)
	command := BuildSSHCommand(osType, string(vmfr.UID), vmfr.Status.MountPath, vmfr.Spec.SourcePath)

	logger.Info("Executing restore command", "command", command)

	// Run command with timeout (issue #29)
	// If rsync hangs (frozen filesystem, network stall, NFS deadlock), fail fast instead of waiting indefinitely
	restoreCtx, cancel := context.WithTimeout(ctx, restoreTimeout)
	defer cancel()
	stdout, stderr, err := sshClient.RunCommand(restoreCtx, command)
	if err != nil {
		// Distinguish timeout from other errors for better debugging
		if restoreCtx.Err() == context.DeadlineExceeded {
			return failRestore(ctx, r, vmfr, fmt.Errorf("restore command timeout"), "restore command timed out after 10 minutes")
		}
		detail := fmt.Sprintf("restore command failed: %s\nstdout: %s\nstderr: %s", err.Error(), TruncateOutput(stdout, 50), TruncateOutput(stderr, 50))
		if IsHelperMissingError(err) {
			err = fmt.Errorf("guest helper not found or a required command is missing; ensure the guest VM is configured for file restore operations: %w", err)
			detail += "\n\nGuest helper not found or a required command is missing. Ensure the guest VM is configured for file restore operations."
		}
		return failRestore(ctx, r, vmfr, err, detail)
	}

	logger.Info("Restore command completed", "stdout", stdout, "stderr", stderr)

	// Determine next phase based on mode
	var nextPhase restorev1alpha1.RestorePhase
	var eventMsg string

	patch := client.MergeFrom(vmfr.DeepCopy())

	if vmfr.Spec.SourcePath == "" {
		// Manual mode: volume is mounted, transition to VolumeReady
		// RestoredFilesCount stays nil (no automatic file transfer performed)
		nextPhase = restorev1alpha1.RestorePhaseVolumeReady
		eventMsg = "Volume mounted at " + vmfr.Status.MountPath + ", ready for manual restore"
		logger.Info("Manual mode: transitioning to VolumeReady")
		vmfr.Status.Phase = nextPhase
		if err := r.Status().Patch(ctx, vmfr, patch); err != nil {
			logger.Error(err, "Failed to update status during phase transition", "targetPhase", nextPhase)
			return ctrl.Result{}, err
		}
	} else {
		// Automatic mode: persist file count before phase so a failed phase patch cannot
		// cause the restore command to be re-run on retry (issue #9).
		fileCount := ParseRestoredFileCount(stdout)
		if fileCount < 0 {
			logger.Info("WARNING: guest helper did not emit a file count line; reporting 0")
			fileCount = 0
		}
		vmfr.Status.RestoredFilesCount = &fileCount
		if err := r.Status().Patch(ctx, vmfr, patch); err != nil {
			logger.Error(err, "Failed to persist restoredFilesCount after restore command", "filesRestored", fileCount)
			return ctrl.Result{}, err
		}
		nextPhase = restorev1alpha1.RestorePhaseCleanup
		eventMsg = fmt.Sprintf("Restored %d files, cleaning up", fileCount)
		logger.Info("Automatic mode: transitioning to Cleanup", "filesRestored", fileCount)
		patch = client.MergeFrom(vmfr.DeepCopy())
		vmfr.Status.Phase = nextPhase
		if err := r.Status().Patch(ctx, vmfr, patch); err != nil {
			logger.Error(err, "Failed to update status during phase transition", "targetPhase", nextPhase)
			return ctrl.Result{}, err
		}
	}

	// Log transition and emit event
	r.Recorder.Event(vmfr, corev1.EventTypeNormal, string(nextPhase), eventMsg)
	logger.Info("Phase transition", "oldPhase", restorev1alpha1.RestorePhaseRestoring,
		"newPhase", nextPhase)

	// Status patch triggers the next reconcile for Cleanup/VolumeReady; do not Requeue here
	// or a stale cache read can re-enter Restoring and run the restore command twice.
	return ctrl.Result{}, nil
}

// handleVolumeReadyPhase handles manual restore mode - volume is mounted, waiting for user.
func handleVolumeReadyPhase(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Manual mode: volume is hotplugged, do nothing, wait for user
	logger.Info("Manual restore mode: volume is ready, waiting for user to complete restore")

	// Do not requeue - user will delete CR when done
	return ctrl.Result{}, nil
}

// handleCleanupPhase unplugs the volume and transitions to Succeeded.
func handleCleanupPhase(ctx context.Context, r *VirtualMachineFileRestoreReconciler, vmfr *restorev1alpha1.VirtualMachineFileRestore) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Refresh restoredFilesCount before any branch that depends on it (normal unplug or VM deleted).
	if err := preserveRestoredFilesCount(ctx, r, vmfr); err != nil {
		return ctrl.Result{}, err
	}

	// Rate limit cleanup checks to avoid rapid reconciliation loops from VMI updates.
	if lastCheck := getAnnotationTime(vmfr, annotationLastCleanupCheck); lastCheck != nil {
		timeSinceLastCheck := time.Since(*lastCheck)
		detachStart := getAnnotationTime(vmfr, annotationCleanupDetachStart)
		if timeSinceLastCheck < retryBaseInterval && (detachStart == nil || time.Since(*detachStart) < cleanupDetachTimeout) {
			remainingWait := retryBaseInterval - timeSinceLastCheck
			if detachStart != nil {
				remaining := time.Until(detachStart.Add(cleanupDetachTimeout))
				if remaining > 0 && remaining < remainingWait {
					remainingWait = remaining
				}
			}
			logger.Info("Rate limiting cleanup detachment check", "remainingWait", remainingWait)
			return ctrl.Result{RequeueAfter: remainingWait}, nil
		}
	}

	// Get target VM
	vm := &v1.VirtualMachine{}
	vmKey := client.ObjectKey{
		Name:      vmfr.Spec.Target.Name,
		Namespace: vmfr.Namespace,
	}
	if err := r.Get(ctx, vmKey, vm); err != nil {
		if errors.IsNotFound(err) {
			// VM deleted during restore (issue #10)
			// Check if we successfully restored files before VM was deleted
			if vmfr.Status.RestoredFilesCount != nil {
				logger.Info("Target VM was deleted after restore completed", "filesRestored", *vmfr.Status.RestoredFilesCount)
				return transitionPhase(ctx, r, vmfr, restorev1alpha1.RestorePhaseSucceeded,
					fmt.Sprintf("Restored %d files (VM was deleted during cleanup)", *vmfr.Status.RestoredFilesCount))
			}
			// VM deleted before restore completed
			return failRestore(ctx, r, vmfr, err, "target VM was deleted before restore could complete")
		}
		return failRestore(ctx, r, vmfr, err, "failed to get target VM for cleanup")
	}

	// Unplug volume
	if err := UnplugVolume(ctx, r.Client, vmfr, vm); err != nil {
		return failRestore(ctx, r, vmfr, err, "failed to unplug volume from VM")
	}

	volumeName := GetVolumeName(vmfr.Name)
	logger.Info("Volume unplugged from VM spec", "volumeName", volumeName)

	// Issue #17: Verify volume is removed from VMI before completing
	vmi := &v1.VirtualMachineInstance{}
	vmiKey := client.ObjectKey{
		Name:      vmfr.Spec.Target.Name,
		Namespace: vmfr.Namespace,
	}
	if err := r.Get(ctx, vmiKey, vmi); err != nil {
		if !errors.IsNotFound(err) {
			return failRestore(ctx, r, vmfr, err, "failed to get VMI for unplug verification")
		}
		// VMI gone, volume is definitely detached
	} else {
		// Check if volume still exists in VMI status
		for _, volumeStatus := range vmi.Status.VolumeStatus {
			if volumeStatus.Name == volumeName {
				if detachStart := getAnnotationTime(vmfr, annotationCleanupDetachStart); detachStart != nil && time.Since(*detachStart) >= cleanupDetachTimeout {
					logger.Info("Volume detachment verification timed out, completing restore as succeeded", "volumeName", volumeName)
					timeoutMsg := fmt.Sprintf("Files restored successfully, but volume detachment could not be verified after %s.", cleanupDetachTimeout)
					r.Recorder.Event(vmfr, corev1.EventTypeWarning, "CleanupVerificationTimedOut", timeoutMsg)
					condPatch := client.MergeFrom(vmfr.DeepCopy())
					setCondition(&vmfr.Status.Conditions, metav1.Condition{
						Type:               "RestoreCompleted",
						Status:             metav1.ConditionTrue,
						ObservedGeneration: vmfr.Generation,
						LastTransitionTime: metav1.Now(),
						Reason:             "CleanupVerificationTimedOut",
						Message:            timeoutMsg,
					})
					if err := r.Status().Patch(ctx, vmfr, condPatch); err != nil {
						return ctrl.Result{}, fmt.Errorf("failed to set cleanup timeout condition: %w", err)
					}
					return transitionPhase(ctx, r, vmfr, restorev1alpha1.RestorePhaseSucceeded, restoreSuccessMessage(vmfr))
				}
				attempt := getAnnotationInt32(vmfr, annotationCleanupRetries) + 1
				logger.Info("Volume still in VMI status, waiting for detachment", "volumeName", volumeName, "attempt", attempt)
				return incrementRetryAndRequeue(ctx, r, vmfr, cleanupRetryType, retryBaseInterval)
			}
		}
	}

	logger.Info("Volume successfully detached from VM", "volumeName", volumeName)

	// Clear cleanup retry annotations using an explicit null-key patch so concurrent
	// annotations added by other writers are preserved.
	if err := deleteAnnotations(ctx, r.Client, vmfr, annotationCleanupRetries, annotationLastCleanupCheck, annotationCleanupDetachStart); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clear cleanup retry annotations: %w", err)
	}

	// Record event
	r.Recorder.Event(vmfr, corev1.EventTypeNormal, "VolumeUnplugged", "Volume unplugged from VM")

	return transitionPhase(ctx, r, vmfr, restorev1alpha1.RestorePhaseSucceeded, restoreSuccessMessage(vmfr))
}

// ParseRestoredFileCount extracts a file count from guest helper stdout.
// Only lines carrying the "[filerestore] " prefix are considered, avoiding
// false positives from rsync/robocopy verbose output (e.g. filenames starting with digits).
// Returns -1 when no parseable count line is found.
func ParseRestoredFileCount(stdout string) int32 {
	const prefix = "[filerestore] "
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		if count, ok := matchFileCount(strings.TrimPrefix(line, prefix)); ok {
			return count
		}
	}
	return -1
}

func matchFileCount(line string) (int32, bool) {
	var count int32
	if n, err := fmt.Sscanf(line, "%d files restored", &count); n == 1 && err == nil {
		return count, true
	}
	return 0, false
}
