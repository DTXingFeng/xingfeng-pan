//go:build js && wasm

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"syscall/js"
)

type computerWorker struct{ base string }

func (w *computerWorker) request(ctx context.Context, method, path, lease string, body, dst any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	var req *http.Request
	if body == nil {
		req, err = http.NewRequestWithContext(ctx, method, w.base+path, nil)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, w.base+path, bytes.NewReader(data))
	}
	if err != nil {
		return err
	}
	req.Header.Set("X-Job-Lease", lease)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var envelope struct {
		Message string
		Data    json.RawMessage
	}
	if err = json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return errors.New(envelope.Message)
	}
	if dst != nil {
		return json.Unmarshal(envelope.Data, dst)
	}
	return nil
}

func main() {
	js.Global().Set("hashFrame", js.FuncOf(func(_ js.Value, args []js.Value) any {
		rgba := make([]byte, args[0].Length())
		js.CopyBytesToGo(rgba, args[0])
		rgb := rgba[:len(rgba)/4*3]
		for i := 0; i < len(rgba)/4; i++ {
			copy(rgb[3*i:3*i+3], rgba[4*i:4*i+3])
		}
		hash, ok := hashVideoFrame(rgb, args[1].Int(), args[2].Int())
		if !ok {
			return nil
		}
		return []any{float64(uint32(hash)), float64(uint32(hash >> 32))}
	}))
	js.Global().Set("matchJob", js.FuncOf(func(_ js.Value, args []js.Value) any {
		worker := computerWorker{base: args[0].String()}
		job := computeJob{ID: int64(args[1].Int()), Cursor: int64(args[2].Int()), Lease: args[3].String()}
		callback := args[4]
		go func() {
			err := worker.matchVideos(context.Background(), job)
			if err != nil {
				callback.Invoke(err.Error())
			} else {
				callback.Invoke("")
			}
		}()
		return nil
	}))
	select {}
}
