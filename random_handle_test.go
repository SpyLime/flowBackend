package main

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestRandomHandle(t *testing.T) {
	f := newMapsFixture(t, "randomhandle")
	var a, again, b string
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		var err error
		if a, err = ensureRandomHandleTx(tx, "google_newcomer"); err != nil {
			return err
		}
		if again, err = ensureRandomHandleTx(tx, "google_newcomer"); err != nil {
			return err
		}
		b, err = ensureRandomHandleTx(tx, "google_other")
		return err
	}))
	assert.Regexp(t, regexp.MustCompile(`^[a-z]+-[a-z]+-[0-9]{3}$`), a)
	assert.Equal(t, a, again, "kept once given")
	assert.NotEqual(t, a, b)
	assert.True(t, isRandomHandle(a))
	for _, h := range []string{"alice-smith", "quiet-otter", "quiet-otter-12", "quiet-unicorn-123", "my-quiet-otter-123"} {
		assert.False(t, isRandomHandle(h), h)
	}
	// existing users keep the handle they have
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		h, err := ensureRandomHandleTx(tx, "google_alice")
		assert.Equal(t, "alice-smith", h)
		return err
	}))
}
