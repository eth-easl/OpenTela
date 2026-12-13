package scion

// stream.go adapts quic-go streams to the libp2p network.MuxedStream
// interface. The implementation is adapted from go-libp2p's QUIC transport
// (p2p/transport/quic/stream.go, MIT licensed).

import (
	"errors"
	"math"

	"github.com/libp2p/go-libp2p/core/network"

	"github.com/quic-go/quic-go"
)

const (
	reset quic.StreamErrorCode = 0
)

type stream struct {
	*quic.Stream
}

var _ network.MuxedStream = stream{}

func parseStreamError(err error) error {
	if err == nil {
		return err
	}
	se := &quic.StreamError{}
	if errors.As(err, &se) {
		var code network.StreamErrorCode
		if se.ErrorCode > math.MaxUint32 {
			code = network.StreamCodeOutOfRange
		} else {
			code = network.StreamErrorCode(se.ErrorCode)
		}
		err = &network.StreamError{
			ErrorCode:      code,
			Remote:         se.Remote,
			TransportError: se,
		}
	}
	ae := &quic.ApplicationError{}
	if errors.As(err, &ae) {
		var code network.ConnErrorCode
		if ae.ErrorCode > math.MaxUint32 {
			code = network.ConnCodeOutOfRange
		} else {
			code = network.ConnErrorCode(ae.ErrorCode)
		}
		err = &network.ConnError{
			ErrorCode:      code,
			Remote:         ae.Remote,
			TransportError: ae,
		}
	}
	return err
}

func (s stream) Read(b []byte) (n int, err error) {
	n, err = s.Stream.Read(b)
	return n, parseStreamError(err)
}

func (s stream) Write(b []byte) (n int, err error) {
	n, err = s.Stream.Write(b)
	return n, parseStreamError(err)
}

func (s stream) Reset() error {
	s.CancelRead(reset)
	s.CancelWrite(reset)
	return nil
}

func (s stream) ResetWithError(errCode network.StreamErrorCode) error {
	s.CancelRead(quic.StreamErrorCode(errCode))
	s.CancelWrite(quic.StreamErrorCode(errCode))
	return nil
}

func (s stream) Close() error {
	s.CancelRead(reset)
	return s.Stream.Close()
}

func (s stream) CloseRead() error {
	s.CancelRead(reset)
	return nil
}

func (s stream) CloseWrite() error {
	return s.Stream.Close()
}
