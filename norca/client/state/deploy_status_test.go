// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The health of an allocation is that of one deployment. A client that ends between the write
// of an update to another deployment and that of the cleared health does not take it over.
func TestStateDB_DeploymentStatus_OtherDeployment(t *testing.T) {
	ci.Parallel(t)
	testDB(t, func(t *testing.T, db StateDB) {
		status := &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
		must.NoError(t, db.PutDeploymentStatus("alloc", "first", status))
		for deployment, expected := range map[string]*structs.AllocDeploymentStatus{"first": status, "second": nil, "": nil} {
			stored, err := db.GetDeploymentStatus("alloc", deployment)
			must.NoError(t, err)
			must.Eq(t, expected, stored)
		}
	})
}
