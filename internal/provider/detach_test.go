package provider

import (
	"testing"
	"time"

	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/0xphuong/rke-nodegroup-autoscaler/internal/protos"
	"github.com/0xphuong/rke-nodegroup-autoscaler/internal/state"
)

func (e *env) attach(t *testing.T, node, name string) {
	t.Helper()
	pv := "pv-" + name
	va := &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: storagev1.VolumeAttachmentSpec{Attacher: "csi", NodeName: node,
			Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &pv}},
	}
	if _, err := e.kube.StorageV1().VolumeAttachments().Create(e.ctx, va, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) deleteNode(t *testing.T, r state.Record) {
	t.Helper()
	if _, err := e.p.NodeGroupDeleteNodes(e.ctx, &protos.NodeGroupDeleteNodesRequest{Id: "app",
		Nodes: []*protos.ExternalGrpcNode{{Name: r.Name, ProviderID: r.ProviderID}}}); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteWaitsForVolumeDetach(t *testing.T) {
	e := newEnv(t)
	r, _ := e.runningInstance(t)
	e.attach(t, r.Name, "csi-1")
	e.attach(t, "other-node", "csi-2")
	e.deleteNode(t, r)
	if len(e.cloud.deletes) != 0 {
		t.Fatalf("VM deleted while its volume is attached: %v", e.cloud.deletes)
	}
	e.now = e.now.Add(time.Minute)
	e.p.ReconcileOnce(e.ctx)
	if len(e.cloud.deletes) != 0 {
		t.Fatal("still attached: keep waiting")
	}
	_ = e.kube.StorageV1().VolumeAttachments().Delete(e.ctx, "csi-1", metav1.DeleteOptions{})
	e.p.ReconcileOnce(e.ctx)
	if len(e.cloud.deletes) != 1 {
		t.Fatalf("detached: the VM must be deleted, deletes %v", e.cloud.deletes)
	}
	e.p.ReconcileOnce(e.ctx)
	if _, ok := e.p.Store.Get(r.Name); ok {
		t.Fatal("record must be gone")
	}
}

func TestDeleteDetachWaitTimesOut(t *testing.T) {
	e := newEnv(t)
	r, _ := e.runningInstance(t)
	e.attach(t, r.Name, "csi-1")
	e.deleteNode(t, r)
	e.now = e.now.Add(detachWait - time.Second)
	e.p.ReconcileOnce(e.ctx)
	if len(e.cloud.deletes) != 0 {
		t.Fatal("deleted before the detach wait ended")
	}
	e.now = e.now.Add(2 * time.Second)
	e.p.ReconcileOnce(e.ctx)
	if len(e.cloud.deletes) != 1 {
		t.Fatalf("after the detach wait the VM must go anyway, deletes %v", e.cloud.deletes)
	}
}

func TestDeleteNotReadyNodeDoesNotWait(t *testing.T) {
	e := newEnv(t)
	r, _ := e.runningInstance(t)
	e.attach(t, r.Name, "csi-1")
	e.setReady(t, r.Name, false)
	e.deleteNode(t, r)
	if len(e.cloud.deletes) != 1 {
		t.Fatalf("a NotReady node never detaches by itself: delete at once, deletes %v", e.cloud.deletes)
	}
}
