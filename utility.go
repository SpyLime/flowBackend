package main

import (
	"crypto/rand"
	"math/big"
	"time"
)

// Clock is an interface that provides the current time.
type Clock interface {
	Now() time.Time
	// Add Tick method to the interface
	Tick()
}

const (
	KeyUsers                 = "users"
	KeyTopics                = "topics"
	KeyNodes                 = "nodes"
	KeyEdges                 = "edges"
	KeyUser                  = 0
	KeyAdmin                 = 1
	KeyReputationDeleter     = 200
	KeyReputationEditor      = 100
	KeyReputationContributor = 50
)

// Define a custom type for context keys to avoid collisions
type contextKey string

// Define context keys
const (
	userInfoKey contextKey = "user"
)

func RandomString(n int) string {
	letters := "0123456789"
	//
	ret := make([]byte, n)
	for i := 0; i < n; i++ {
		num, _ := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		ret[i] = letters[num.Int64()]
	}

	return string(ret)
}

// AppClock is the real-time Clock used in production.
type AppClock struct {
}

func (*AppClock) Now() time.Time {
	return time.Now()
}

// Add these methods to satisfy the Clock interface
func (*AppClock) Tick() {
	// AppClock uses real time, so Tick does nothing
}

func (*AppClock) TickOne(d time.Duration) {
	// AppClock uses real time, so TickOne does nothing
}
