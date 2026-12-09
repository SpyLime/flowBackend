package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAuthLogReason(t *testing.T) {
	l := &recentLog{}
	l.Logf("%s", "exchange failed - oauth2: \"invalid_client\" \"AADSTS7000222: The provided client secret keys are expired.\" - 500 - 1.2.3.4 - /auth/microsoft/callback?code=abc&state=st1 [caused by x]")
	l.Logf("%s", "unexpected state - no error - 403 - 1.2.3.4 - /auth/microsoft/callback?code=def&state=st2 [caused by x]")
	assert.Equal(t, `exchange failed: oauth2: "invalid_client" "AADSTS7000222: The provided client secret keys are expired."`, l.reasonFor("st1"))
	assert.Equal(t, "unexpected state", l.reasonFor("st2"))
	assert.Equal(t, "", l.reasonFor("other"))
	assert.Equal(t, "", l.reasonFor(""))
}
