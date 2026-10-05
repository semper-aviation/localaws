package cdk

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/secrets"
)

// awsGuard is the AWS a synth command sees: localaws's secrets through
// Secrets Manager, localaws's account from STS GetCallerIdentity (the CDK
// CLI asks for it on every run), and a refusal for every other call. An
// app that reads a secret while it synthesizes (to fill in a stack's
// settings) then works with no credentials, and nothing it does can read or
// change real AWS.
type awsGuard struct {
	url     string
	account string
	srv     *http.Server
	secrets *secrets.API

	mu      sync.Mutex
	refused []string
}

func startAWSGuard(local *config.Local) (*awsGuard, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	g := &awsGuard{
		url:     "http://" + ln.Addr().String(),
		account: local.AccountID,
		secrets: &secrets.API{Region: local.Region, Account: local.AccountID, Values: local.SecretValues()},
	}
	g.srv = &http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = g.srv.Serve(ln) }()
	return g, nil
}

func (g *awsGuard) close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = g.srv.Shutdown(ctx)
}

// credentialScope finds the service in a SigV4 Authorization header:
// Credential=<key>/<date>/<region>/<service>/aws4_request.
var credentialScope = regexp.MustCompile(`Credential=[^/]+/[^/]+/[^/]+/([^/]+)/aws4_request`)

func (g *awsGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	target := r.Header.Get("X-Amz-Target")
	if strings.HasPrefix(target, "secretsmanager.") {
		g.secrets.ServeHTTP(w, r)
		return
	}
	if target == "AWSSecurityTokenServiceV20110615.GetCallerIdentity" || isQueryAction(r, "GetCallerIdentity") {
		g.callerIdentity(w, target != "")
		return
	}
	call := target
	if call == "" {
		call = r.Method + " " + r.URL.Path
		if m := credentialScope.FindStringSubmatch(r.Header.Get("Authorization")); m != nil {
			call = m[1] + " " + call
		}
	}
	g.mu.Lock()
	if !slices.Contains(g.refused, call) {
		g.refused = append(g.refused, call)
	}
	g.mu.Unlock()
	// A 4xx the SDKs do not retry, so the call fails at once.
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.WriteHeader(http.StatusForbidden)
	fmt.Fprintf(w, `{"__type":"AccessDeniedException","message":"localaws: a synth may only read localaws's secrets, not call %s"}`, strings.ReplaceAll(call, `"`, `'`))
}

// isQueryAction reports whether r is an AWS query-protocol call of action.
func isQueryAction(r *http.Request, action string) bool {
	if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		return false
	}
	form, err := url.ParseQuery(string(body))
	return err == nil && form.Get("Action") == action
}

func (g *awsGuard) callerIdentity(w http.ResponseWriter, json bool) {
	arn := "arn:aws:iam::" + g.account + ":user/localaws"
	if json {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		fmt.Fprintf(w, `{"Account":%q,"Arn":%q,"UserId":"AIDALOCALAWS"}`, g.account, arn)
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	fmt.Fprintf(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>%s</Arn><UserId>AIDALOCALAWS</UserId><Account>%s</Account></GetCallerIdentityResult><ResponseMetadata><RequestId>localaws</RequestId></ResponseMetadata></GetCallerIdentityResponse>`, arn, g.account)
}

// refusedCalls lists the AWS calls the synth made that were refused.
func (g *awsGuard) refusedCalls() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.refused)
}

// environ is the command's environment: the caller's without any AWS
// setting (credentials, profiles, endpoints, config files), then dummy
// credentials, the configured region and every endpoint pointing here.
func (g *awsGuard) environ(local *config.Local) []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "AWS_")
	})
	return append(env,
		"AWS_ACCESS_KEY_ID=localaws",
		"AWS_SECRET_ACCESS_KEY=localaws",
		"AWS_REGION="+local.Region,
		"AWS_DEFAULT_REGION="+local.Region,
		"AWS_ENDPOINT_URL="+g.url,
		"AWS_ENDPOINT_URL_SECRETS_MANAGER="+g.url,
		"AWS_CONFIG_FILE="+os.DevNull,
		"AWS_SHARED_CREDENTIALS_FILE="+os.DevNull,
		"AWS_EC2_METADATA_DISABLED=true",
		// The CDK CLI reports usage to AWS unless told not to.
		"CDK_DISABLE_CLI_TELEMETRY=true",
	)
}
