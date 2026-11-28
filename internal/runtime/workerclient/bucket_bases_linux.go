package workerclient

import (
	"context"
	"encoding/json"
	"errors"
)

// BucketBaseRegistration names an already verified immutable object. A
// Worker-local broker serves fresh connections over a protected Unix socket.
type BucketBaseRegistration struct {
	ResourceID     string `json:"resource_id"`
	ClosureDigest  string `json:"closure_digest"`
	ManifestDigest string `json:"manifest_digest"`
	MemberDigest   string `json:"member_digest"`
	MemberBytes    int64  `json:"member_bytes"`
	BrokerSocket   string `json:"broker_socket"`
}

func (c Client) RegisterBucketBase(ctx context.Context, in BucketBaseRegistration) error {
	raw, _, err := c.call(ctx, request{Method: "RegisterBucketBase", Payload: in}, nil, nil)
	if err != nil {
		return err
	}
	var observed BucketBaseRegistration
	if err := json.Unmarshal(raw, &observed); err != nil {
		return err
	}
	in.BrokerSocket = ""
	if in != observed {
		return errors.New("Worker Bucket base receipt differs")
	}
	return nil
}
