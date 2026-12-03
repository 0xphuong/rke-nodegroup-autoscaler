package provider

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/0xphuong/rke-nodegroup-autoscaler/internal/state"
)

// detachWait bounds how long the deletion of a VM waits for CSI to detach its volumes. Deleting the VM never
// deletes data volumes (only the root disk goes, see the cloud drivers), but a volume detached cleanly by CSI is
// unmounted and flushed first, and is free for its next node at once instead of after the cloud force-detaches it.
const detachWait = 5 * time.Minute

// volumeAttachments returns the VolumeAttachments still on the node of r, when waiting for them makes sense: the
// node exists and is Ready, so kubelet can unmount and the attach/detach controller detach. A NotReady or missing
// node never detaches by itself; its VM is deleted right away (data volumes survive it). Errors are logged and mean
// "do not wait".
func (p *Provider) volumeAttachments(ctx context.Context, r state.Record) []string {
	n, err := p.Kube.CoreV1().Nodes().Get(ctx, r.Name, metav1.GetOptions{})
	if err != nil || n.Spec.ProviderID != r.ProviderID || !nodeReady(*n) {
		return nil
	}
	list, err := p.Kube.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{})
	if err != nil {
		p.Log.Error("list volume attachments; deleting the VM without waiting for detach", "node", r.Name, "err", err)
		return nil
	}
	var out []string
	for _, va := range list.Items {
		if va.Spec.NodeName == n.Name {
			pv := ""
			if va.Spec.Source.PersistentVolumeName != nil {
				pv = *va.Spec.Source.PersistentVolumeName
			}
			out = append(out, va.Name+"("+pv+")")
		}
	}
	return out
}
