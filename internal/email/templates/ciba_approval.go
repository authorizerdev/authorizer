package templates

const (
	// CIBAApprovalSubject is the default subject of a CIBA approval email.
	CIBAApprovalSubject = "{{.agent_name}} is asking for your approval"
	// CIBAApprovalTemplate is the default body of a CIBA approval email. The
	// binding message is the agent's own text and is labelled as such; the
	// email links to Authorizer's approval page, where the user signs in and
	// decides. html/template escapes every value.
	CIBAApprovalTemplate = `
<!DOCTYPE html>
<html>
	<head>
		<meta charset="UTF-8">
		<meta content="width=device-width, initial-scale=1" name="viewport">
		<title>Approval request</title>
	</head>
	<body style="font-family: sans-serif; color: #1f2937; margin: 0; padding: 24px;">
		<div style="max-width: 560px; margin: 0 auto;">
			{{if .organization.logo}}<img src="{{.organization.logo}}" alt="{{.organization.name}}" style="max-height: 48px;">{{end}}
			<h2 style="margin: 16px 0 8px;">{{.agent_name}} is asking for your approval</h2>
			<p style="margin: 0 0 16px;">An application acting for your {{.organization.name}} account wants to do the following. Nothing happens unless you approve it.</p>
			{{if .details}}
			<p style="margin: 0 0 4px; color: #6b7280;">The action, as described by {{.agent_name}} (not verified by {{.organization.name}}):</p>
			<table style="border-collapse: collapse; margin: 0 0 16px;">
				{{range .details}}<tr><td style="padding: 2px 12px 2px 0; color: #6b7280;">{{.key}}</td><td style="padding: 2px 0;">{{.value}}</td></tr>{{end}}
			</table>
			{{end}}
			<p style="margin: 0 0 4px; color: #6b7280;">Message from {{.agent_name}} (not verified by {{.organization.name}}):</p>
			<p style="margin: 0 0 16px; padding: 8px 12px; background: #f3f4f6; border-radius: 4px;">{{.binding_message}}</p>
			<p style="margin: 0 0 16px;"><a href="{{.approval_url}}" style="display: inline-block; padding: 10px 18px; background: #3b82f6; color: #ffffff; text-decoration: none; border-radius: 4px;">Review the request</a></p>
			<p style="margin: 0; color: #6b7280; font-size: 13px;">This request expires in {{.expires_in_minutes}} minutes. You will be asked to sign in before you can approve. If you were not expecting it, open the link and choose "Deny and block".</p>
		</div>
	</body>
</html>
`
)
