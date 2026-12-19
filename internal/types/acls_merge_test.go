package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMergeAcls_NilMeansNotScanned(t *testing.T) {
	a := Acls{ResourceType: "Topic", ResourceName: "orders", Principal: "User:app", Operation: "Read", PermissionType: "Allow"}
	b := Acls{ResourceType: "Topic", ResourceName: "payments", Principal: "User:app", Operation: "Write", PermissionType: "Allow"}

	tests := []struct {
		name     string
		new, old []Acls
		want     []Acls
	}{
		{"never scanned stays not scanned", nil, nil, nil},
		{"first scan finds none", []Acls{}, nil, []Acls{}},
		{"rescan not authorized keeps earlier none", nil, []Acls{}, []Acls{}},
		{"rescan not authorized keeps earlier acls", nil, []Acls{a}, []Acls{a}},
		{"first scan finds acls", []Acls{a}, nil, []Acls{a}},
		{"rescan finds none keeps earlier acls (append-only)", []Acls{}, []Acls{a}, []Acls{a}},
		{"union", []Acls{b}, []Acls{a}, []Acls{a, b}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeAcls(tt.new, tt.old)
			if tt.want == nil {
				assert.Nil(t, got)
				return
			}
			assert.NotNil(t, got)
			assert.ElementsMatch(t, tt.want, got)
		})
	}
}
