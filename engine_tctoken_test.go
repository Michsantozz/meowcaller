package meowcaller

import (
	"testing"
	"time"
)

func TestTCTokenIsIssuedOncePerBucket(t *testing.T) {
	bucketStart := time.Unix(int64(tcTokenBucket/time.Second)*3000, 0)
	issued := bucketStart.Add(time.Hour)
	if !shouldIssueTCToken(time.Time{}, issued) {
		t.Fatal("a contact that never got a token is due one")
	}
	if shouldIssueTCToken(issued, bucketStart.Add(tcTokenBucket-time.Second)) {
		t.Fatal("a second token went out inside the bucket of the first")
	}
	if !shouldIssueTCToken(issued, bucketStart.Add(tcTokenBucket)) {
		t.Fatal("no token is due in the bucket after the last one issued")
	}
}
