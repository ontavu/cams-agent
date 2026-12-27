// Copyright (c) 2022-2024 The authors (see the AUTHORS file)
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package main

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/ontavu/cams-api/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

// testHub is the hub as the agent's three calls reach it, served in-process:
// what each call carried, and what each upload received.
type testHub struct {
	pb.UnimplementedRegistrarServer
	pb.UnimplementedControllerServer
	pb.UnimplementedUploaderServer

	// endUpload, when set, is asked after each frame an upload receives
	// whether the hub ends it there, and with what: a nil error ends it as a
	// success. Set before the hub serves, and only read after.
	endUpload func(upload, frames int) (bool, error)

	// ended, when set, is told how each upload the hub did not end itself did:
	// io.EOF when the agent finished it. Set before the hub serves.
	ended chan error

	mutex   sync.Mutex
	calls   []hubCall
	uploads [][]*pb.DownstreamMediaFrame
}

// hubCall is one call as the hub saw it.
type hubCall struct {
	method string
	md     metadata.MD

	// certificate is whether the caller presented a certificate.
	certificate bool
}

func (h *testHub) record(ctx context.Context, method string) {
	md, _ := metadata.FromIncomingContext(ctx)
	call := hubCall{method: method, md: md.Copy()}
	if p, ok := peer.FromContext(ctx); ok {
		if info, ok := p.AuthInfo.(credentials.TLSInfo); ok {
			call.certificate = len(info.State.PeerCertificates) > 0
		}
	}
	h.mutex.Lock()
	defer h.mutex.Unlock()
	h.calls = append(h.calls, call)
}

func (h *testHub) Register(ctx context.Context, _ *pb.RegisterRequest) (*pb.None, error) {
	h.record(ctx, "Register")
	return &pb.None{}, nil
}

// Control sends one order and ends, so that the caller knows the call went
// through.
func (h *testHub) Control(stream pb.Controller_ControlServer) error {
	h.record(stream.Context(), "Control")
	return stream.Send(&pb.DownstreamControlRequest{
		StreamID: "cam",
		Command:  pb.DownstreamCommandType_DOWNSTREAM_COMMAND_TYPE_PLAY,
	})
}

func (h *testHub) MediaUpload(stream pb.Uploader_MediaUploadServer) error {
	h.record(stream.Context(), "MediaUpload")
	h.mutex.Lock()
	n := len(h.uploads)
	h.uploads = append(h.uploads, nil)
	h.mutex.Unlock()

	for frames := 1; ; frames++ {
		f, err := stream.Recv()
		if err != nil && h.ended != nil {
			h.ended <- err
		}
		if errors.Is(err, io.EOF) {
			return stream.SendAndClose(&pb.None{})
		}
		if err != nil {
			return err
		}
		h.mutex.Lock()
		h.uploads[n] = append(h.uploads[n], f)
		h.mutex.Unlock()

		if h.endUpload == nil {
			continue
		}
		if end, err := h.endUpload(n, frames); end {
			if err != nil {
				return err
			}
			return stream.SendAndClose(&pb.None{})
		}
	}
}

// seen is a copy of what the hub has seen so far.
func (h *testHub) seen() ([]hubCall, [][]*pb.DownstreamMediaFrame) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	uploads := make([][]*pb.DownstreamMediaFrame, len(h.uploads))
	for i, frames := range h.uploads {
		uploads[i] = append([]*pb.DownstreamMediaFrame(nil), frames...)
	}
	return append([]hubCall(nil), h.calls...), uploads
}

// serveHub serves the hub on a loopback port, over creds, or in cleartext when
// they are nil, and returns its address.
func serveHub(t *testing.T, hub *testHub, creds credentials.TransportCredentials) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var opts []grpc.ServerOption
	if creds != nil {
		opts = append(opts, grpc.Creds(creds))
	}
	srv := grpc.NewServer(opts...)
	pb.RegisterRegistrarServer(srv, hub)
	pb.RegisterControllerServer(srv, hub)
	pb.RegisterUploaderServer(srv, hub)

	served := make(chan error, 1)
	go func() { served <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return lis.Addr().String()
}
