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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/ontavu/cams-agent/errkind"
	"github.com/ontavu/cams-agent/mediabus"
	"github.com/ontavu/cams-agent/upagent"
	"github.com/ontavu/cams-api/pb"
	"github.com/ontavu/cams-api/wire"
	"github.com/ontavu/cams-go-utils/utils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// frameTypeToPB maps a bus frame onto the gRPC enum.
//
// The mapping is a switch and not a cast on purpose. cams-api's hub.proto is
// the source of truth for the wire and may be renumbered; the bus has its own
// values, and neither should be able to silently reinterpret the other. An
// unknown type is refused rather than sent as UNSPECIFIED, which the hub could
// only discard.
func frameTypeToPB(t mediabus.FrameType) (pb.DownstreamMediaFrameType, error) {
	switch t {
	case mediabus.FrameSDP:
		return pb.DownstreamMediaFrameType_DOWNSTREAM_MEDIA_FRAME_TYPE_SDP, nil
	case mediabus.FrameRTP:
		return pb.DownstreamMediaFrameType_DOWNSTREAM_MEDIA_FRAME_TYPE_RTP, nil
	case mediabus.FrameRTCP:
		return pb.DownstreamMediaFrameType_DOWNSTREAM_MEDIA_FRAME_TYPE_RTCP, nil
	default:
		return pb.DownstreamMediaFrameType_DOWNSTREAM_MEDIA_FRAME_TYPE_UNSPECIFIED,
			fmt.Errorf("media frame type %d %w", byte(t), errkind.ErrNotValid)
	}
}

// reopenInterval is the least time between two uploads one sink opens without
// a new session description. An upload cut under a camera that still streams is
// reopened at once, but one the hub ends as soon as it opens would otherwise be
// reopened as fast as the camera sends frames.
const reopenInterval = time.Second

const (
	// streamIdle is how long a camera sends nothing before its stream is over
	// and its upload is ended. Longer than the camera's agent waits for a
	// packet before it gives the stream up, so that an upload is not ended
	// under a stream that still runs. One that was would be reopened by the
	// next frame, as after any other end.
	streamIdle = 6 * time.Second

	// endTimeout is how long the hub may take to answer an upload that ended.
	// The next stream of the camera waits meanwhile, on the bus.
	endTimeout = 2 * time.Second
)

// grpcMediaSink is the media upstream of one camera: it pulls the frames the
// camera pushes and forwards them to the hub.
//
// It is the passive side of the media bus, so it binds at construction and the
// camera connects to it. Its state is touched only from the serving goroutine,
// so it needs no lock.
//
// A session description opens an upload, and the next one replaces it. When the
// camera stops, its upload ends: until then the hub would hold the last fragment
// open, and show whoever comes next a recording that stopped as a live one. An
// upload can also end under a camera that still streams -- the proxy in front of
// the hub ends every upload after an hour, and the hub may end one -- and the
// sink then opens another, sends it the last session description, and goes on
// with the frames. The hub starts its session afresh on it, and waits for a
// keyframe.
type grpcMediaSink struct {
	puller *mediabus.Puller

	userID   string
	camID    string
	endpoint string
	dial     upagent.Dialer

	// open starts an upload of the camera's stream, and now is the clock the
	// reopens are paced by: openUpload and time.Now when nil, and something
	// else in the tests.
	open func(ctx context.Context) (pb.Uploader_MediaUploadClient, io.Closer, error)
	now  func() time.Time

	// The upload in progress, if any, and the connection it holds.
	cnx    io.Closer
	upload pb.Uploader_MediaUploadClient

	// sdp is the camera's last session description, kept to begin another
	// upload of the same stream; opened is when the last upload was opened, or
	// an attempt made at it.
	sdp    *pb.DownstreamMediaFrame
	opened time.Time

	// droppedNoStream counts the frames that came with no upload to take them:
	// before any session description, or while one that ended waits to be
	// reopened.
	droppedNoStream atomic.Uint64
}

// NewGrpcMediaSink binds the media endpoint at bindURL. Nothing is dialled
// towards the hub yet: a gRPC stream is opened, with dial, when a camera
// announces one.
func NewGrpcMediaSink(userID, camID, endpoint string, dial upagent.Dialer, bindURL string) (*grpcMediaSink, error) {
	puller, err := mediabus.ListenPull("cam "+camID, bindURL)
	if err != nil {
		return nil, err
	}
	sink := &grpcMediaSink{
		puller:   puller,
		userID:   userID,
		camID:    camID,
		endpoint: endpoint,
		dial:     dial,
	}
	if err := puller.OnIdle(streamIdle, sink.onIdle); err != nil {
		return nil, errors.Join(err, puller.Close())
	}
	return sink, nil
}

// Close releases the media endpoint of a sink that will never Run.
func (sink *grpcMediaSink) Close() error {
	return sink.puller.Close()
}

// Run consumes the media of the camera until the context is cancelled.
func (sink *grpcMediaSink) Run(ctx context.Context) {
	defer sink.closeStream()
	sink.puller.Serve(ctx, sink.onFrame)
}

// onFrame forwards one frame, opening an upload when the camera announces a
// stream.
//
// An error ends the sink, and the camera with it: a session description no
// upload could be opened for, as before, or what forward says no other upload
// would change.
func (sink *grpcMediaSink) onFrame(ctx context.Context, f mediabus.Frame) error {
	kind, err := frameTypeToPB(f.Type)
	if err != nil {
		return err
	}

	// The payload is only valid until this returns, and marshalling the message
	// copies it, so it does not need copying here -- but for a session
	// description, which is kept.
	frame := &pb.DownstreamMediaFrame{Type: kind, Payload: f.Payload, Track: uint32(f.Track)}

	switch {
	case f.Type == mediabus.FrameSDP:
		// A banner starts an attempt. Whatever came before is over: a camera
		// only sends one after establishing a fresh RTSP session.
		sink.closeStream()
		frame.Payload = bytes.Clone(f.Payload)
		sink.sdp = frame
		if err := sink.openStream(ctx); err != nil {
			return fmt.Errorf("open upload: %w", err)
		}
	case sink.sdp == nil:
		// Media with no banner before it: the hub could not interpret it, so it
		// is counted rather than forwarded blindly.
		sink.droppedNoStream.Add(1)
		return nil
	}

	return sink.forward(ctx, frame)
}

// onIdle ends the upload of a camera that sends nothing more, if one is open:
// the hub is told that nothing follows, and answers once it has what came.
func (sink *grpcMediaSink) onIdle(ctx context.Context) {
	if sink.upload == nil {
		return
	}

	// CloseAndRecv has no deadline of its own, and closing the connection is
	// what releases it.
	cnx := sink.cnx
	timer := time.AfterFunc(endTimeout, func() {
		if err := cnx.Close(); err != nil {
			utils.Logger.Debug().Err(err).Str("cam", sink.camID).Msg("upload close")
		}
	})
	_, err := sink.upload.CloseAndRecv()
	if !timer.Stop() {
		// It closed the connection, or is about to.
		sink.cnx = nil
	}
	sink.upload = nil
	sink.closeStream()

	switch {
	case err == nil:
		utils.Logger.Info().Str("cam", sink.camID).Msg("upload ended with its stream")
	case ctx.Err() == nil:
		utils.Logger.Warn().Err(err).Str("cam", sink.camID).Msg("upload end")
	}
}

// forward sends one frame on the upload in progress.
//
// When there is none, or it ended under the frame, it opens another at once and
// sends it the session description, then the frame. Unless an upload was opened
// less than reopenInterval ago: the frame is then dropped and counted, and a
// later one tries again.
//
// It returns an error only when no other upload would help: the sink is
// stopping, or the hub refused the agent's credential.
func (sink *grpcMediaSink) forward(ctx context.Context, frame *pb.DownstreamMediaFrame) error {
	if sink.upload != nil {
		err := sink.send(frame)
		if err == nil {
			return nil
		}
		if err := sink.cut(ctx, err); err != nil {
			return err
		}
	}

	if sink.clock().Sub(sink.opened) < reopenInterval {
		sink.droppedNoStream.Add(1)
		return nil
	}
	if err := sink.openStream(ctx); err != nil {
		if final := sink.final(ctx, err); final != nil {
			return final
		}
		utils.Logger.Warn().Err(err).Str("cam", sink.camID).Msg("upload reopen")
		sink.droppedNoStream.Add(1)
		return nil
	}
	utils.Logger.Info().Str("cam", sink.camID).Uint64("dropped", sink.droppedNoStream.Swap(0)).
		Msg("upload reopened")

	// The session description first, which the frame may be.
	next := []*pb.DownstreamMediaFrame{sink.sdp}
	if frame != sink.sdp {
		next = append(next, frame)
	}
	for _, f := range next {
		if err := sink.send(f); err != nil {
			if err := sink.cut(ctx, err); err != nil {
				return err
			}
			sink.droppedNoStream.Add(1)
			return nil
		}
	}
	return nil
}

// send sends one frame on the upload in progress.
//
// The timestamp is taken here rather than at capture: the bus hop is
// in-process, so the difference is not measurable, and this is the last point
// that still belongs to the agent. It tells the hub how long a packet took to
// arrive, which nothing else on the wire can express -- the RTP timestamps are
// the camera's own clock, with no relation to wall time.
func (sink *grpcMediaSink) send(frame *pb.DownstreamMediaFrame) error {
	frame.ForwardedUnixNanos = time.Now().UnixNano()
	return sink.upload.Send(frame)
}

// cut closes the upload a Send failed on, and returns what forward returns when
// no other upload would help, or nil.
//
// Send says io.EOF when the hub ended the call, and the hub's reason is then the
// answer to CloseAndRecv.
func (sink *grpcMediaSink) cut(ctx context.Context, sendErr error) error {
	err := sendErr
	if errors.Is(err, io.EOF) {
		if _, rerr := sink.upload.CloseAndRecv(); rerr != nil {
			err = rerr
		}
	}
	sink.closeStream()

	if final := sink.final(ctx, err); final != nil {
		return final
	}
	utils.Logger.Warn().Err(err).Str("cam", sink.camID).
		Msg("upload ended while the camera streams; reopening it")
	return nil
}

// final returns err, said as the end of the sink, when no other upload would
// help, and nil otherwise. Another upload would not help a sink that is
// stopping, nor a credential the hub refused, which it would only send again:
// the camera stops, and the hub has to ask for it again.
func (sink *grpcMediaSink) final(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("upload: %w", err)
	case status.Code(err) == codes.Unauthenticated:
		return fmt.Errorf("upload: the hub refused this agent's credential, "+
			"most likely revoked or mistyped: %w", err)
	default:
		return nil
	}
}

// openStream opens an upload and makes it the one in progress. When is noted
// whether it opens or not: a failed attempt counts towards reopenInterval as
// much as one that opened.
func (sink *grpcMediaSink) openStream(ctx context.Context) error {
	sink.opened = sink.clock()
	open := sink.open
	if open == nil {
		open = sink.openUpload
	}
	upload, cnx, err := open(ctx)
	if err != nil {
		return err
	}
	sink.upload, sink.cnx = upload, cnx
	return nil
}

// openUpload dials the hub and opens an upload of the camera's stream.
//
// The stream travels in the metadata whatever the credential: the proxy in front
// of the hub reads it to refuse an upload of a camera not bound to this agent.
// The account only when the agent names one.
func (sink *grpcMediaSink) openUpload(ctx context.Context) (pb.Uploader_MediaUploadClient, io.Closer, error) {
	cnx, err := sink.dial(ctx, sink.endpoint)
	if err != nil {
		return nil, nil, fmt.Errorf("dial: %w", err)
	}

	ctx = wire.WithSession(metadata.AppendToOutgoingContext(
		upagent.WithAccount(ctx, sink.userID), wire.KeyStream, sink.camID))

	upload, err := pb.NewUploaderClient(cnx).MediaUpload(ctx)
	if err != nil {
		if cerr := cnx.Close(); cerr != nil {
			utils.Logger.Warn().Err(cerr).Str("cam", sink.camID).Msg("upload close")
		}
		return nil, nil, fmt.Errorf("call: %w", err)
	}
	return upload, cnx, nil
}

func (sink *grpcMediaSink) clock() time.Time {
	if sink.now != nil {
		return sink.now()
	}
	return time.Now()
}

func (sink *grpcMediaSink) closeStream() {
	if sink.upload != nil {
		if err := sink.upload.CloseSend(); err != nil {
			utils.Logger.Warn().Err(err).Str("cam", sink.camID).Msg("upload close send")
		}
		sink.upload = nil
	}
	if sink.cnx != nil {
		if err := sink.cnx.Close(); err != nil {
			utils.Logger.Warn().Err(err).Str("cam", sink.camID).Msg("upload close")
		}
		sink.cnx = nil
	}
	if dropped := sink.droppedNoStream.Swap(0); dropped > 0 {
		utils.Logger.Warn().
			Uint64("frames", dropped).
			Str("cam", sink.camID).
			Msg("media frames arrived with no stream open")
	}
}
