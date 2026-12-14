// Copyright Confidential Containers Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build debug

package userdata

const AuthorizedKeysPath = "/run/ssh/authorized_keys"

var WriteFilesList = append(defaultWriteFilesList, AuthorizedKeysPath)
