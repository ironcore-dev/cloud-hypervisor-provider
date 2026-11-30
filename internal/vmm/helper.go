// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package vmm

import (
	"fmt"
	"net/http"
)

func validateStatus(status int) error {
	switch {
	case status >= http.StatusOK && status < http.StatusMultipleChoices:
		return nil
	default:
		return fmt.Errorf("invalid status: %d", status)
	}
}
