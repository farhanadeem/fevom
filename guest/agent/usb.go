package agent

import (
	"context"
	"encoding/json"
	"net"

	api "fev/proto/agent"
	"fev/proto/jsonrpc"
)

type USB interface {
	USBReserve(p api.USBAttachParams) (USBAttacher, error)
	USBDetach(port int) error
	USBList() api.USBList
}

type Serial interface {
	SerialSet(names []string) ([]string, error)
}

type Keys interface {
	KeysSet(keys []api.KeyInfo) ([]api.KeyNode, error)
}

type USBAttacher interface {
	Attach(ctx context.Context, conn net.Conn) (api.USBPort, error)
	Release()
}

func (s *Server) handleUSB(ctx context.Context, c *jsonrpc.Conn, method string, params json.RawMessage) (any, bool, error) {
	switch method {
	case api.MethodUSBAttach, api.MethodUSBDetach, api.MethodUSBList:
	case api.MethodSerialSet:
		sr, ok := s.Sys.(Serial)
		if !ok {
			return nil, true, failed(ErrNotImplemented)
		}
		p, err := jsonrpc.Bind[api.SerialSetParams](params)
		if err != nil {
			return nil, true, err
		}
		if len(p.Ports) > api.MaxSerialPorts {
			return nil, true, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "serial.set: at most %d ports", api.MaxSerialPorts)
		}
		for _, n := range p.Ports {
			if err := api.CheckSerialPort(n); err != nil {
				return nil, true, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "%v", err)
			}
		}
		ports, err := sr.SerialSet(p.Ports)
		if err != nil {
			return nil, true, failed(err)
		}
		return api.SerialSet{Ports: ports}, true, nil
	case api.MethodKeysSet:
		ks, ok := s.Sys.(Keys)
		if !ok {
			return nil, true, failed(ErrNotImplemented)
		}
		p, err := jsonrpc.Bind[api.KeysSetParams](params)
		if err != nil {
			return nil, true, err
		}
		if len(p.Keys) > api.MaxKeys {
			return nil, true, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "keys.set: at most %d keys", api.MaxKeys)
		}
		seen := map[string]bool{}
		for _, k := range p.Keys {
			if err := api.CheckKey(k); err != nil {
				return nil, true, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "%v", err)
			}
			if seen[k.ID] {
				return nil, true, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "keys.set: key %s twice", k.ID)
			}
			seen[k.ID] = true
		}
		keys, err := ks.KeysSet(p.Keys)
		if err != nil {
			return nil, true, failed(err)
		}
		return api.KeysSet{Keys: keys}, true, nil
	default:
		return nil, false, nil
	}
	u, ok := s.Sys.(USB)
	if !ok {
		return nil, true, failed(ErrNotImplemented)
	}
	switch method {
	case api.MethodUSBList:
		return u.USBList(), true, nil
	case api.MethodUSBDetach:
		p, err := jsonrpc.Bind[api.USBDetachParams](params)
		if err != nil {
			return nil, true, err
		}
		if p.Port < 1 || p.Port > api.USBPorts {
			return nil, true, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "usb.detach: no port %d", p.Port)
		}
		return api.Empty{}, true, failed(u.USBDetach(p.Port))
	}
	p, err := jsonrpc.Bind[api.USBAttachParams](params)
	if err != nil {
		return nil, true, err
	}
	if err := api.CheckUSBAttach(p); err != nil {
		return nil, true, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "%v", err)
	}
	res, err := u.USBReserve(p)
	if err != nil {
		return nil, true, failed(err)
	}
	op, err := s.startOperation(ctx, c, method, true, func(ctx context.Context, op *operation) (any, error) {
		conn, err := op.stream()
		if err != nil {
			res.Release()
			return nil, err
		}
		port, err := res.Attach(ctx, conn)
		if err != nil {
			return nil, err
		}
		return port, nil
	})
	if err != nil {
		res.Release()
		return nil, true, failed(err)
	}
	return op, true, nil
}
