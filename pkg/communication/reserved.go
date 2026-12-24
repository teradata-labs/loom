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

package communication

// ErrorReplyMetadataKey is the reserved metadata key that marks a bus message as
// an error reply published by a spawned agent. Publishers other than the
// spawned-agent loop must not set it: the Publish RPC and the publish tool
// reject it, so that no caller can make spawned agents skip a prompt or forge an
// error reply.
const ErrorReplyMetadataKey = "loom.error_reply"
