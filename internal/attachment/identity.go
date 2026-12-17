package attachment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storage "distort/api/v1alpha1"
)

const (
	GrantAnnotation       = "storage.distort.io/granted-attachment-uid"
	FingerprintAnnotation = "storage.distort.io/partition-request-fingerprint"
	Finalizer             = "storage.distort.io/attachment-fencing"
	ForceDetachAnnotation = "storage.distort.io/force-detach-node"
	AccessReadyCondition  = "AccessReady"
)

func Name(volumeUID types.UID) string {
	return "nvme-attach-" + strings.ToLower(string(volumeUID))
}

func HostNQN(nodeID string) string {
	digest := sha256.Sum256([]byte(nodeID))
	return "nqn.2026-01.io.distort:host-" + hex.EncodeToString(digest[:16])
}

// Reserve records the attachment lifetime on the observed partition version.
// A concurrent CSI delete uses that same version as a precondition. Only one
// write can win. The marker alone never authorizes a host.
func Reserve(ctx context.Context, writer client.Writer, live *storage.NVMePartition, a *storage.NVMeVolumeAttachment) error {
	if a.UID == "" || live.UID == "" || !live.DeletionTimestamp.IsZero() || !a.DeletionTimestamp.IsZero() ||
		live.Namespace != a.Namespace || a.Spec.VolumeRef.Name != live.Name || a.Spec.VolumeRef.UID != string(live.UID) {
		return fmt.Errorf("cannot reserve a changed or terminating volume")
	}
	if live.Annotations[GrantAnnotation] != string(a.UID) {
		next := live.DeepCopy()
		if next.Annotations == nil {
			next.Annotations = map[string]string{}
		}
		next.Annotations[GrantAnnotation] = string(a.UID)
		if err := writer.Patch(ctx, next, client.MergeFromWithOptions(live, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		*live = *next
	}
	return nil
}
