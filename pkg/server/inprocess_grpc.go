// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"net"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// inProcessGRPCTarget is the target a client dials to reach an InProcessGRPC.
// The passthrough scheme hands the name to the dialer unresolved; the dialer
// ignores it and connects to the in-memory listener.
const inProcessGRPCTarget = "passthrough:///loom-in-process"

// inProcessGRPCBuffer is the size of each in-memory connection's buffer.
const inProcessGRPCBuffer = 1 << 20

// InProcessGRPC is a gRPC server that listens only in memory. It gives the
// HTTP gateway a connection to the service that never touches the network,
// so it does not depend on how the network listener is secured: the gateway
// needs no certificate to trust and no client certificate to present, and
// its traffic cannot be read or reached from outside the process.
//
// It is a real gRPC server. A call through it runs the server options it was
// started with, so start it with the same interceptor chain as the network
// gRPC server: a gateway route then requires exactly what the gRPC door
// requires.
type InProcessGRPC struct {
	server *grpc.Server
	lis    *bufconn.Listener
}

// StartInProcessGRPC starts a gRPC server on an in-memory listener. register
// registers the services it serves; opts are its server options (the
// interceptor chain). Stop it when the program shuts down.
func StartInProcessGRPC(register func(grpc.ServiceRegistrar), opts ...grpc.ServerOption) *InProcessGRPC {
	g := &InProcessGRPC{
		server: grpc.NewServer(opts...),
		lis:    bufconn.Listen(inProcessGRPCBuffer),
	}
	register(g.server)
	go func() {
		// Serve returns when Stop closes the listener.
		_ = g.server.Serve(g.lis)
	}()
	return g
}

// Target is the address to dial with DialOptions.
func (g *InProcessGRPC) Target() string {
	return inProcessGRPCTarget
}

// DialOptions are the options a client needs to reach the server: a dialer
// for the in-memory listener, and no transport security, because the
// connection never leaves the process.
func (g *InProcessGRPC) DialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return g.lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}
}

// Stop stops the server and closes the listener. Calls in flight are ended.
func (g *InProcessGRPC) Stop() {
	g.server.Stop()
}
