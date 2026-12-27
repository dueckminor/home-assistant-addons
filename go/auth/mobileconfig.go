package auth

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"strings"
	"text/template"

	"github.com/google/uuid"
)

var mobileconfigTemplate = template.Must(template.New("mobileconfig").Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>PayloadType</key>
	<string>Configuration</string>
	<key>PayloadVersion</key>
	<integer>1</integer>
	<key>PayloadIdentifier</key>
	<string>{{.ProfileIdentifier}}</string>
	<key>PayloadUUID</key>
	<string>{{.ProfileUUID}}</string>
	<key>PayloadDisplayName</key>
	<string>{{.Name}}</string>
	<key>PayloadDescription</key>
	<string>Client certificate for {{.Name}}</string>
	<key>PayloadContent</key>
	<array>
		<dict>
			<key>PayloadType</key>
			<string>com.apple.security.pkcs12</string>
			<key>PayloadVersion</key>
			<integer>1</integer>
			<key>PayloadIdentifier</key>
			<string>{{.CertIdentifier}}</string>
			<key>PayloadUUID</key>
			<string>{{.CertUUID}}</string>
			<key>PayloadDisplayName</key>
			<string>{{.Name}}</string>
			<key>PayloadContent</key>
			<data>{{.Data}}</data>
			<key>Password</key>
			<string>{{.Password}}</string>
		</dict>
	</array>
</dict>
</plist>
`))

// buildMobileconfig wraps a PKCS#12 file into an Apple configuration profile.
// The import password is embedded, so the user isn't asked for it when
// installing the profile.
func buildMobileconfig(name string, pfxData []byte, password string) ([]byte, error) {
	esc := func(s string) string {
		var b bytes.Buffer
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	profileUUID := uuid.NewString()
	certUUID := uuid.NewString()
	var out bytes.Buffer
	err := mobileconfigTemplate.Execute(&out, map[string]string{
		"Name":              esc(name),
		"ProfileIdentifier": "home-assistant-addons.client-cert." + strings.ToLower(profileUUID),
		"ProfileUUID":       strings.ToUpper(profileUUID),
		"CertIdentifier":    "home-assistant-addons.client-cert.pkcs12." + strings.ToLower(certUUID),
		"CertUUID":          strings.ToUpper(certUUID),
		"Data":              base64.StdEncoding.EncodeToString(pfxData),
		"Password":          esc(password),
	})
	return out.Bytes(), err
}
