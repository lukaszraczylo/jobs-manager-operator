package v1beta1_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"raczylo.com/jobs-manager-operator/api/v1beta1"
)

func TestManagedJobStatusUnmarshal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    v1beta1.ManagedJobStatus
		wantErr bool
	}{
		{name: "good object", input: `{"phase":"running","observedGeneration":3}`, want: v1beta1.ManagedJobStatus{Phase: "running", ObservedGeneration: 3}},
		{name: "good legacy string", input: `"succeeded"`, want: v1beta1.ManagedJobStatus{Phase: "succeeded"}},
		{name: "edge empty string", input: `""`, want: v1beta1.ManagedJobStatus{}},
		{name: "edge null", input: `null`, want: v1beta1.ManagedJobStatus{}},
		{name: "bad number", input: `7`, wantErr: true},
		{name: "bad unterminated", input: `"running`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var mj v1beta1.ManagedJob
			err := json.Unmarshal([]byte(`{"status":`+tt.input+`}`), &mj)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, mj.Status)
		})
	}
}
