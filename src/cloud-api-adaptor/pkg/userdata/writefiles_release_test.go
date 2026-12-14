// Copyright Confidential Containers Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build !debug

package userdata

import "testing"

func TestProvisionAuthorizedKeys(t *testing.T) {
	testProvisionAuthorizedKeys(t, false)
}
