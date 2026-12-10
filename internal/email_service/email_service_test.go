package email_service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConfigureAndValidation(t *testing.T) {
	t.Cleanup(func() {
		Configure(Config{})
	})

	Configure(Config{})
	require.False(t, IsConfigured())

	require.Equal(t, TLSModeTLS, NormalizeTLSMode("TLS"))
	require.Equal(t, TLSModeNone, NormalizeTLSMode("none"))
	require.Equal(t, TLSModeStartTLS, NormalizeTLSMode("unknown"))

	Configure(Config{
		Enabled: true,
		Host:    "smtp.example.com",
		TLSMode: "tls",
		From:    "noreply@example.com",
	})
	require.True(t, IsConfigured())

	err := SendEmail("Subject", "Body", "", "")
	require.Error(t, err)
}

func TestRenderBrandedTemplates(t *testing.T) {
	text, htmlBody := RenderInvitationEmail("Studio <One>", "admin", "https://studio.example.com", "https://studio.example.com/invite?token=ABCD-EFGH-2345", "ABCD-EFGH-2345")
	require.Contains(t, text, "ABCD-EFGH-2345")
	require.Contains(t, text, "https://studio.example.com/invite?token=ABCD-EFGH-2345")
	require.Contains(t, htmlBody, "#FAF6F1")
	require.Contains(t, htmlBody, "Studio &lt;One&gt;")
	require.Contains(t, htmlBody, "ABCD-EFGH-2345")
	require.Contains(t, htmlBody, "user-select:all")

	resetText, resetHTML := RenderPasswordResetEmail("Test Studio", "https://studio.example.com", "https://studio.example.com/reset-password?token=ZXCV-BNML-9876", "ZXCV-BNML-9876")
	require.Contains(t, resetText, "ZXCV-BNML-9876")
	require.Contains(t, resetHTML, "Reset your Clustta password")

	testText, testHTML := RenderTestEmail("Test Studio")
	require.Contains(t, testText, "Test Studio")
	require.Contains(t, testHTML, "Mail delivery is working")

	bounceHTML := RenderDeepLinkBouncePage("Join Studio", "Open Studio in Clustta", "Launching...", "clustta://invite?token=ABCD-EFGH-2345", "ABCD-EFGH-2345", "https://studio.example.com")
	require.Contains(t, bounceHTML, "clustta://invite?token=ABCD-EFGH-2345")
	require.Contains(t, bounceHTML, "copyCodeBtn")
	require.Contains(t, bounceHTML, "window.location.href = deepLink")
}
