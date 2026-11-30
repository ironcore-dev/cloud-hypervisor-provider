// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"

	iri "github.com/ironcore-dev/ironcore/iri/apis/machine/v1alpha1"
)

func (s *Server) UpdateVolume(ctx context.Context, request *iri.UpdateVolumeRequest) (*iri.UpdateVolumeResponse, error) {
	//TODO implement me
	return &iri.UpdateVolumeResponse{}, nil
}
