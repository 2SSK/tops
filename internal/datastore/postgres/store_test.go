package postgres

import (
	"strings"
	"testing"

	persistencespb "go.temporal.io/server/api/persistence/v1"
	"google.golang.org/protobuf/proto"
)

// TestClusterID: the id out of a row as Temporal writes it; another encoding or bytes that
// are not a ClusterMetadata are errors, never an empty id that would match nothing.
func TestClusterID(t *testing.T) {
	data, err := proto.Marshal(&persistencespb.ClusterMetadata{ClusterName: "tops-e2e", ClusterId: "bcc386f8-0d1e-4c3a-9b52-6f0e2a7d1c44", HistoryShardCount: 512})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := clusterID(data, "Proto3"); err != nil || id != "bcc386f8-0d1e-4c3a-9b52-6f0e2a7d1c44" {
		t.Errorf("id = %q, %v", id, err)
	}
	if _, err := clusterID(data, "Json"); err == nil || !strings.Contains(err.Error(), `data encoded as "Json", want Proto3`) {
		t.Errorf("Json: %v", err)
	}
	if _, err := clusterID([]byte{0xff}, "Proto3"); err == nil || !strings.HasPrefix(err.Error(), "decode cluster metadata: ") {
		t.Errorf("garbage: %v", err)
	}
}
