package email_service

import (
	"encoding/json"
	"fmt"
	"html"
	"strings"
)

func renderCardEmail(title, headline, bodyHTML string) string {
	safeTitle := html.EscapeString(title)
	safeHeadline := html.EscapeString(headline)

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>%s</title>
  <!--[if !mso]><!-->
  <link href="https://fonts.googleapis.com/css2?family=Bricolage+Grotesque:wght@600;700;800&amp;display=swap" rel="stylesheet">
  <!--<![endif]-->
  <style>
    .headline { font-family: 'Bricolage Grotesque', -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif; }
    @media only screen and (max-width: 600px) {
      .card-section { padding-left: 28px !important; padding-right: 28px !important; }
    }
  </style>
</head>
<body style="margin:0; padding:0; background-color:transparent; font-family:-apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif;">
  <table role="presentation" width="100%%" cellpadding="0" cellspacing="0" style="width:100%%; background-color:transparent;">
    <tr>
      <td align="center" style="padding:40px 20px;">
        <table role="presentation" width="100%%" cellpadding="0" cellspacing="0" style="width:100%%; max-width:640px; background-color:#FAF6F1; border-radius:36px; overflow:hidden;">
          <tr>
            <td class="card-section" style="padding:48px 48px 0;">
              <table role="presentation" cellpadding="0" cellspacing="0">
                <tr>
                  <td style="padding-right:10px; vertical-align:middle;">
                    <img src="https://clustta.com/icons/clustta.png" alt="" width="36" height="36" style="display:block; width:36px; height:36px; border:0;">
                  </td>
                  <td style="vertical-align:middle;">
                    <span class="headline" style="font-size:26px; font-weight:800; color:#1A1035; letter-spacing:0.2px;">Clustta</span>
                  </td>
                </tr>
              </table>
            </td>
          </tr>
          <tr>
            <td class="card-section" style="padding:40px 48px 32px;">
              <h1 class="headline" style="margin:0 0 24px; font-size:28px; line-height:1.3; color:#1A1035; font-weight:800;">%s</h1>
              %s
            </td>
          </tr>
          <tr>
            <td class="card-section" style="padding:0 48px;">
              <div style="border-top:1px solid #E4DCD1; font-size:1px; line-height:1px;">&nbsp;</div>
            </td>
          </tr>
          <tr>
            <td class="card-section" style="padding:32px 48px 40px;">
              <p style="margin:0; font-size:12px; line-height:1.6; color:#8A8478;">
                Sent by your self-hosted Clustta Studio server.
              </p>
            </td>
          </tr>
        </table>
      </td>
    </tr>
  </table>
</body>
</html>`, safeTitle, safeHeadline, bodyHTML)
}

// RenderInvitationEmail builds plain-text and branded HTML content for a studio invite.
// webBounceLink should be an http(s) URL so webmail clients highlight and open the CTA button.
func RenderInvitationEmail(studioName, roleName, serverURL, webBounceLink, code string) (string, string) {
	safeStudio := html.EscapeString(studioName)
	safeRole := html.EscapeString(roleName)
	safeServer := html.EscapeString(serverURL)
	safeLink := html.EscapeString(webBounceLink)
	safeCode := html.EscapeString(code)

	text := fmt.Sprintf(
		"You have been invited to join %s on Clustta as %s.\n\nOpen in Clustta:\n%s\n\nOr enter these details in Clustta:\nStudio URL: %s\nInvite Code: %s\n\nThis invitation expires in 7 days.",
		studioName, roleName, webBounceLink, serverURL, code,
	)

	bodyHTML := fmt.Sprintf(`
      <p style="margin:0 0 20px; font-size:16px; line-height:1.6; color:#2B2B2B;">You've been invited to join <strong>%s</strong> on Clustta as <strong>%s</strong>.</p>
      <table role="presentation" cellpadding="0" cellspacing="0" style="margin:24px 0;"><tr><td style="background-color:#5B2A9D; border-radius:12px;"><a href="%s" target="_blank" rel="noopener" style="display:inline-block; padding:14px 24px; color:#FFFFFF; font-size:16px; font-weight:700; text-decoration:none;">Open in Clustta</a></td></tr></table>
      <div style="margin:20px 0; padding:20px 24px; background-color:#EFE5FA; border-radius:16px; color:#1A1035; text-align:center;">
        <div style="font-size:12px; font-weight:700; text-transform:uppercase; letter-spacing:1px; color:#5B2A9D; margin-bottom:8px;">Invite Code (click to select)</div>
        <div style="font-size:26px; line-height:1.2; font-weight:800; letter-spacing:3px; font-family:monospace; user-select:all; -webkit-user-select:all;">%s</div>
      </div>
      <p style="margin:0 0 12px; font-size:14px; line-height:1.6; color:#2B2B2B;"><strong>Studio URL:</strong> <span style="user-select:all; -webkit-user-select:all;">%s</span></p>
      <p style="margin:0; font-size:14px; line-height:1.6; color:#8A8478;">This invitation expires in 7 days. Click the button above to launch Clustta Desktop, or copy the invite code and connect to your Studio URL.</p>`,
		safeStudio, safeRole, safeLink, safeCode, safeServer,
	)

	return text, renderCardEmail(
		fmt.Sprintf("You're invited to join %s on Clustta", studioName),
		"You're invited to collaborate!",
		strings.TrimSpace(bodyHTML),
	)
}

// RenderPasswordResetEmail builds plain-text and branded HTML content for password recovery.
func RenderPasswordResetEmail(studioName, serverURL, webBounceLink, code string) (string, string) {
	safeStudio := html.EscapeString(studioName)
	safeServer := html.EscapeString(serverURL)
	safeLink := html.EscapeString(webBounceLink)
	safeCode := html.EscapeString(code)

	text := fmt.Sprintf(
		"A password reset was requested for your %s account on Clustta.\n\nOpen in Clustta:\n%s\n\nOr enter these details in Clustta:\nStudio URL: %s\nReset Code: %s\n\nThis code expires in 30 minutes. If you did not request this, you can safely ignore this email.",
		studioName, webBounceLink, serverURL, code,
	)

	bodyHTML := fmt.Sprintf(`
      <p style="margin:0 0 20px; font-size:16px; line-height:1.6; color:#2B2B2B;">We received a request to reset your password for <strong>%s</strong>.</p>
      <table role="presentation" cellpadding="0" cellspacing="0" style="margin:24px 0;"><tr><td style="background-color:#5B2A9D; border-radius:12px;"><a href="%s" target="_blank" rel="noopener" style="display:inline-block; padding:14px 24px; color:#FFFFFF; font-size:16px; font-weight:700; text-decoration:none;">Reset password in Clustta</a></td></tr></table>
      <div style="margin:20px 0; padding:20px 24px; background-color:#EFE5FA; border-radius:16px; color:#1A1035; text-align:center;">
        <div style="font-size:12px; font-weight:700; text-transform:uppercase; letter-spacing:1px; color:#5B2A9D; margin-bottom:8px;">Reset Code (click to select)</div>
        <div style="font-size:26px; line-height:1.2; font-weight:800; letter-spacing:3px; font-family:monospace; user-select:all; -webkit-user-select:all;">%s</div>
      </div>
      <p style="margin:0 0 12px; font-size:14px; line-height:1.6; color:#2B2B2B;"><strong>Studio URL:</strong> <span style="user-select:all; -webkit-user-select:all;">%s</span></p>
      <p style="margin:0; font-size:14px; line-height:1.6; color:#8A8478;">This reset code expires in 30 minutes. If you did not request a password reset, you can safely ignore this email.</p>`,
		safeStudio, safeLink, safeCode, safeServer,
	)

	return text, renderCardEmail(
		fmt.Sprintf("%s: password recovery", studioName),
		"Reset your Clustta password",
		strings.TrimSpace(bodyHTML),
	)
}

// RenderTestEmail builds plain-text and branded HTML content for SMTP test emails.
func RenderTestEmail(studioName string) (string, string) {
	safeStudio := html.EscapeString(studioName)
	text := fmt.Sprintf("This is a test email from %s confirming SMTP mail delivery is configured and working.", studioName)
	bodyHTML := fmt.Sprintf(`
      <p style="margin:0 0 20px; font-size:16px; line-height:1.6; color:#2B2B2B;">This is a test email from <strong>%s</strong> confirming your SMTP mail server is configured and working properly.</p>
      <div style="margin:20px 0; padding:18px 20px; background-color:#EFE5FA; border-radius:16px; color:#1A1035; font-size:15px; line-height:1.6;">Invitations and password recovery emails will use this delivery configuration.</div>`,
		safeStudio,
	)

	return text, renderCardEmail(
		fmt.Sprintf("%s test email", studioName),
		"Mail delivery is working",
		strings.TrimSpace(bodyHTML),
	)
}

// RenderDeepLinkBouncePage renders a browser page that forwards to clustta:// and offers one-click copy.
func RenderDeepLinkBouncePage(title, headline, description, deepLink, code, serverURL string) string {
	safeTitle := html.EscapeString(title)
	safeHeadline := html.EscapeString(headline)
	safeDesc := html.EscapeString(description)
	safeDeepLink := html.EscapeString(deepLink)
	safeCode := html.EscapeString(code)
	safeServer := html.EscapeString(serverURL)

	jsDeepLink, _ := json.Marshal(deepLink)
	jsCode, _ := json.Marshal(code)

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>%s</title>
  <link href="https://fonts.googleapis.com/css2?family=Bricolage+Grotesque:wght@600;700;800&amp;display=swap" rel="stylesheet">
  <style>
    body { margin:0; padding:24px; min-height:100vh; box-sizing:border-box; display:flex; align-items:center; justify-content:center; background:#141218; font-family:-apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif; }
    .card { width:100%%; max-width:560px; background:#FAF6F1; border-radius:32px; padding:40px; box-sizing:border-box; color:#1A1035; }
    .brand { display:flex; align-items:center; gap:10px; margin-bottom:28px; }
    .headline { font-family:'Bricolage Grotesque', sans-serif; font-weight:800; margin:0; }
    h1 { font-size:26px; line-height:1.25; margin:0 0 12px; }
    p { font-size:15px; line-height:1.6; color:#2B2B2B; margin:0 0 20px; }
    .actions { display:flex; flex-wrap:wrap; gap:10px; margin:20px 0; }
    .btn { display:inline-flex; align-items:center; justify-content:center; padding:12px 20px; border-radius:12px; font-size:14px; font-weight:700; border:0; cursor:pointer; text-decoration:none; }
    .btn-primary { background:#5B2A9D; color:#FFFFFF; }
    .btn-secondary { background:#EFE5FA; color:#1A1035; }
    .code-box { margin:18px 0; padding:18px 20px; background:#EFE5FA; border-radius:16px; text-align:center; cursor:pointer; transition:opacity .15s; }
    .code-box:hover { opacity:.9; }
    .code-label { font-size:11px; font-weight:700; text-transform:uppercase; letter-spacing:1px; color:#5B2A9D; margin-bottom:6px; }
    .code-value { font-size:24px; font-weight:800; letter-spacing:3px; font-family:monospace; color:#1A1035; }
    .meta { font-size:13px; color:#6D665B; word-break:break-all; }
  </style>
</head>
<body>
  <div class="card">
    <div class="brand">
      <img src="https://clustta.com/icons/clustta.png" alt="" width="32" height="32">
      <span class="headline" style="font-size:22px;">Clustta</span>
    </div>
    <h1 class="headline">%s</h1>
    <p>%s</p>
    <div class="actions">
      <a class="btn btn-primary" href="%s">Open in Clustta</a>
      <button type="button" class="btn btn-secondary" id="copyCodeBtn">Copy Code</button>
      <button type="button" class="btn btn-secondary" id="copyLinkBtn">Copy Link</button>
    </div>
    <div class="code-box" id="codeBox" title="Click to copy code">
      <div class="code-label" id="codeLabel">Code (click to copy)</div>
      <div class="code-value">%s</div>
    </div>
    <div class="meta"><strong>Studio URL:</strong> %s</div>
  </div>
  <script>
    (function () {
      var deepLink = %s;
      var code = %s;
      function copyText(text, btn, defaultLabel) {
        if (navigator.clipboard && navigator.clipboard.writeText) {
          navigator.clipboard.writeText(text).then(function () {
            if (btn) { btn.textContent = 'Copied!'; setTimeout(function () { btn.textContent = defaultLabel; }, 1600); }
          }).catch(function () { fallbackCopy(text, btn, defaultLabel); });
        } else {
          fallbackCopy(text, btn, defaultLabel);
        }
      }
      function fallbackCopy(text, btn, defaultLabel) {
        var el = document.createElement('textarea');
        el.value = text;
        el.style.position = 'fixed';
        el.style.opacity = '0';
        document.body.appendChild(el);
        el.select();
        try { document.execCommand('copy'); } catch (e) {}
        document.body.removeChild(el);
        if (btn) { btn.textContent = 'Copied!'; setTimeout(function () { btn.textContent = defaultLabel; }, 1600); }
      }
      var codeBtn = document.getElementById('copyCodeBtn');
      var linkBtn = document.getElementById('copyLinkBtn');
      var codeBox = document.getElementById('codeBox');
      var codeLabel = document.getElementById('codeLabel');
      if (codeBtn) codeBtn.addEventListener('click', function () { copyText(code, codeBtn, 'Copy Code'); });
      if (linkBtn) linkBtn.addEventListener('click', function () { copyText(deepLink, linkBtn, 'Copy Link'); });
      if (codeBox) codeBox.addEventListener('click', function () { copyText(code, codeLabel, 'Code (click to copy)'); });
      if (deepLink) {
        setTimeout(function () { window.location.href = deepLink; }, 120);
      }
    })();
  </script>
</body>
</html>`, safeTitle, safeHeadline, safeDesc, safeDeepLink, safeCode, safeServer, string(jsDeepLink), string(jsCode))
}
