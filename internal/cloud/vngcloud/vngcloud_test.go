package vngcloud

import (
	"testing"

	compute "github.com/vngcloud/vngcloud-go-sdk/v2/vngcloud/services/compute/v2"
)

func TestDeleteKeepsDataVolumes(t *testing.T) {
	r, ok := deleteRequest("ins-1").(*compute.DeleteServerByIdRequest)
	if !ok {
		t.Fatal("unexpected request type")
	}
	if r.DeleteAllVolume || r.ServerId != "ins-1" {
		t.Errorf("delete must keep data volumes (PersistentVolumes): %+v", r)
	}
}
