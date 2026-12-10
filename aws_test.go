package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	acmtypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	sqtypes "github.com/aws/aws-sdk-go-v2/service/servicequotas/types"
	"github.com/aws/smithy-go/encoding/cbor"
	"github.com/google/go-cmp/cmp"
	"github.com/upbound/function-aws-query/input/v1beta1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/crossplane/function-sdk-go/logging"
	fnv1 "github.com/crossplane/function-sdk-go/proto/v1"
	"github.com/crossplane/function-sdk-go/resource"
)

// respStub is an aws.HTTPClient that returns canned responses in sequence (the
// last one repeats), so the real AWS SDK marshals the request and unmarshals our
// response — exercising the handlers' projection and pagination for real.
type respStub struct {
	bodies      []string
	contentType string
	// headers are extra response headers set on every response.
	headers map[string]string
	// status is the HTTP status of every response; zero means 200.
	status int
	calls  int
	// requests records each marshalled request body, so a test can assert what
	// was actually sent (e.g. that a filter went server-side).
	requests []string
}

func (s *respStub) Do(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		sent, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		s.requests = append(s.requests, string(sent))
	}
	body := s.bodies[s.calls]
	if s.calls < len(s.bodies)-1 {
		s.calls++
	}
	h := http.Header{}
	if s.contentType != "" {
		h.Set("Content-Type", s.contentType)
	}
	for k, v := range s.headers {
		h.Set(k, v)
	}
	status := s.status
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

func stubCfg(rt *respStub) aws.Config {
	return aws.Config{
		Region:           "eu-central-1",
		Credentials:      credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		HTTPClient:       rt,
		RetryMaxAttempts: 1,
	}
}

// cborBody re-encodes a JSON fixture as CBOR for SDK clients that speak Smithy RPC v2 CBOR.
func cborBody(t *testing.T, js string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(js), &v); err != nil {
		t.Fatalf("cborBody: %v", err)
	}
	return string(cbor.Encode(toCBOR(t, v)))
}

func toCBOR(t *testing.T, v any) cbor.Value {
	t.Helper()
	switch x := v.(type) {
	case map[string]any:
		m := cbor.Map{}
		for k, e := range x {
			m[k] = toCBOR(t, e)
		}
		return m
	case []any:
		l := cbor.List{}
		for _, e := range x {
			l = append(l, toCBOR(t, e))
		}
		return l
	case string:
		return cbor.String(x)
	case bool:
		return cbor.Bool(x)
	}
	t.Fatalf("cborBody: unsupported JSON value %T", v)
	return nil
}

func newQuery() *AWSQuery { return &AWSQuery{log: logging.NewNopLogger()} }

// --- pure helpers -----------------------------------------------------------

func TestToEC2Filters(t *testing.T) {
	got := toEC2Filters([]v1beta1.Filter{{Name: "state", Values: []string{"available"}}})
	if len(got) != 1 || aws.ToString(got[0].Name) != "state" || len(got[0].Values) != 1 || got[0].Values[0] != "available" {
		t.Errorf("toEC2Filters wrong result: %+v", got)
	}
	if toEC2Filters(nil) != nil {
		t.Error("toEC2Filters(nil) should be nil")
	}
}

func TestToTagFilters(t *testing.T) {
	got := toTagFilters([]v1beta1.Filter{{Name: "Environment", Values: []string{"prod"}}})
	if len(got) != 1 || aws.ToString(got[0].Key) != "Environment" || got[0].Values[0] != "prod" {
		t.Errorf("toTagFilters wrong result: %+v", got)
	}
	if toTagFilters(nil) != nil {
		t.Error("toTagFilters(nil) should be nil")
	}
}

func TestToSTSTags(t *testing.T) {
	got := toSTSTags(map[string]string{"a": "1", "b": "2"})
	if len(got) != 2 {
		t.Fatalf("expected 2 tags, got %d", len(got))
	}
	seen := map[string]string{}
	for _, tg := range got {
		seen[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
	}
	if seen["a"] != "1" || seen["b"] != "2" {
		t.Errorf("toSTSTags wrong result: %+v", seen)
	}
	if toSTSTags(nil) != nil {
		t.Error("toSTSTags(nil) should be nil")
	}
}

func TestQuotaToMap(t *testing.T) {
	got := quotaToMap(sqtypes.ServiceQuota{
		QuotaCode: aws.String("L-1"), QuotaName: aws.String("VPCs"),
		Unit: aws.String("None"), Adjustable: true, GlobalQuota: false, Value: aws.Float64(5),
	})
	want := map[string]any{
		"quotaCode": "L-1", "quotaName": "VPCs", "unit": "None",
		"adjustable": true, "globalQuota": false, "value": float64(5),
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("quotaToMap: -want +got:\n%s", diff)
	}
	// Value omitted when nil.
	if _, ok := quotaToMap(sqtypes.ServiceQuota{QuotaCode: aws.String("L-2")})["value"]; ok {
		t.Error("value should be omitted when nil")
	}
}

func TestIsGlobalQuery(t *testing.T) {
	for _, q := range []string{"GetCallerIdentity", "DescribeRegions"} {
		if !isGlobalQuery(q) {
			t.Errorf("%s should be global", q)
		}
	}
	if isGlobalQuery("DescribeVpcs") {
		t.Error("DescribeVpcs should not be global")
	}
}

func TestIniRegion(t *testing.T) {
	if got := iniRegion([]byte("[default]\nregion = eu-west-1\n")); got != "eu-west-1" {
		t.Errorf("iniRegion = %q, want eu-west-1", got)
	}
	if got := iniRegion(nil); got != "" {
		t.Errorf("iniRegion(nil) = %q, want empty", got)
	}
}

func TestResolveRegion(t *testing.T) {
	creds := map[string][]byte{"credentials": []byte("[default]\nregion = eu-west-1\n")}
	cases := map[string]struct {
		creds map[string][]byte
		in    *v1beta1.Input
		want  string
	}{
		"InputRegionWins": {creds: creds, in: &v1beta1.Input{Region: aws.String("ap-south-1"), QueryType: "DescribeVpcs"}, want: "ap-south-1"},
		"INIRegion":       {creds: creds, in: &v1beta1.Input{QueryType: "DescribeVpcs"}, want: "eu-west-1"},
		"GlobalFallback":  {creds: map[string][]byte{}, in: &v1beta1.Input{QueryType: "DescribeRegions"}, want: "us-east-1"},
		"EmptyNonGlobal":  {creds: map[string][]byte{}, in: &v1beta1.Input{QueryType: "DescribeVpcs"}, want: ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := resolveRegion(tc.creds, tc.in); got != tc.want {
				t.Errorf("resolveRegion = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWebIdentityTokenRetriever(t *testing.T) {
	t.Run("SecretEmpty", func(t *testing.T) {
		if _, err := webIdentityTokenRetriever(nil, &v1beta1.WebIdentity{RoleARN: "r"}); err == nil {
			t.Error("expected error for empty token secret")
		}
	})
	t.Run("SecretOK", func(t *testing.T) {
		r, err := webIdentityTokenRetriever([]byte("jwt"), &v1beta1.WebIdentity{RoleARN: "r"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tok, _ := r.GetIdentityToken()
		if string(tok) != "jwt" {
			t.Errorf("token = %q, want jwt", tok)
		}
	})
	t.Run("FilesystemNoPath", func(t *testing.T) {
		if _, err := webIdentityTokenRetriever(nil, &v1beta1.WebIdentity{RoleARN: "r", TokenConfig: &v1beta1.TokenConfig{Source: "Filesystem"}}); err == nil {
			t.Error("expected error for missing fsPath")
		}
	})
	t.Run("FilesystemOK", func(t *testing.T) {
		if _, err := webIdentityTokenRetriever(nil, &v1beta1.WebIdentity{RoleARN: "r", TokenConfig: &v1beta1.TokenConfig{Source: "Filesystem", FSPath: aws.String("/tmp/token")}}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})
	t.Run("Unsupported", func(t *testing.T) {
		if _, err := webIdentityTokenRetriever(nil, &v1beta1.WebIdentity{RoleARN: "r", TokenConfig: &v1beta1.TokenConfig{Source: "Bogus"}}); err == nil {
			t.Error("expected error for unsupported source")
		}
	})
}

// --- buildAWSConfig ---------------------------------------------------------

func TestBuildAWSConfig(t *testing.T) {
	iniCreds := map[string][]byte{"credentials": []byte("[default]\naws_access_key_id = AK\naws_secret_access_key = SK\nregion = eu-west-1\n")}

	t.Run("SecretResolvesCredsAndRegion", func(t *testing.T) {
		cfg, err := buildAWSConfig(context.Background(), iniCreds, &v1beta1.Input{QueryType: "DescribeVpcs"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Region != "eu-west-1" {
			t.Errorf("region = %q, want eu-west-1", cfg.Region)
		}
		got, err := cfg.Credentials.Retrieve(context.Background())
		if err != nil {
			t.Fatalf("retrieve: %v", err)
		}
		if got.AccessKeyID != "AK" || got.SecretAccessKey != "SK" {
			t.Errorf("creds = %+v, want AK/SK", got)
		}
	})

	t.Run("SecretEmptyErrors", func(t *testing.T) {
		if _, err := buildAWSConfig(context.Background(), map[string][]byte{}, &v1beta1.Input{QueryType: "DescribeVpcs"}); err == nil {
			t.Error("expected error for missing credentials")
		}
	})

	t.Run("WebIdentityRequiresRoleARN", func(t *testing.T) {
		in := &v1beta1.Input{QueryType: "DescribeRegions", Identity: &v1beta1.Identity{Source: v1beta1.IdentitySourceWebIdentity}}
		if _, err := buildAWSConfig(context.Background(), map[string][]byte{}, in); err == nil {
			t.Error("expected error for missing roleARN")
		}
	})

	t.Run("UnsupportedSource", func(t *testing.T) {
		in := &v1beta1.Input{QueryType: "DescribeRegions", Identity: &v1beta1.Identity{Source: "Bogus"}}
		if _, err := buildAWSConfig(context.Background(), map[string][]byte{}, in); err == nil {
			t.Error("expected error for unsupported source")
		}
	})

	t.Run("IRSANoSecret", func(t *testing.T) {
		in := &v1beta1.Input{QueryType: "DescribeRegions", Identity: &v1beta1.Identity{Source: v1beta1.IdentitySourceIRSA}}
		cfg, err := buildAWSConfig(context.Background(), map[string][]byte{}, in)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Region != "us-east-1" {
			t.Errorf("region = %q, want us-east-1 (global fallback)", cfg.Region)
		}
	})

	t.Run("AssumeRoleChainWires", func(t *testing.T) {
		in := &v1beta1.Input{QueryType: "DescribeVpcs", Identity: &v1beta1.Identity{
			Source:          v1beta1.IdentitySourceSecret,
			AssumeRoleChain: []v1beta1.AssumeRole{{RoleARN: "arn:aws:iam::222:role/x"}},
		}}
		cfg, err := buildAWSConfig(context.Background(), iniCreds, in)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !aws.IsCredentialsProvider(cfg.Credentials, (*stscreds.AssumeRoleProvider)(nil)) {
			t.Errorf("credentials provider = %T, want an assume-role provider", cfg.Credentials)
		}
	})

	t.Run("WebIdentityTokenFileWires", func(t *testing.T) {
		fs := "/var/run/secrets/upbound.io/provider/token"
		in := &v1beta1.Input{QueryType: "DescribeRegions", Identity: &v1beta1.Identity{
			Source: v1beta1.IdentitySourceWebIdentity,
			WebIdentity: &v1beta1.WebIdentity{
				RoleARN:     "arn:aws:iam::111:role/x",
				TokenConfig: &v1beta1.TokenConfig{Source: "Filesystem", FSPath: &fs},
			},
		}}
		cfg, err := buildAWSConfig(context.Background(), map[string][]byte{}, in)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !aws.IsCredentialsProvider(cfg.Credentials, (*stscreds.WebIdentityRoleProvider)(nil)) {
			t.Errorf("credentials provider = %T, want a web identity role provider", cfg.Credentials)
		}
	})
}

func TestRoleSessionName(t *testing.T) {
	custom := "my-session"
	webIdentity := func(wi *v1beta1.WebIdentity) string {
		var o stscreds.WebIdentityRoleOptions
		webIdentityRoleOptions(wi)(&o)
		return o.RoleSessionName
	}
	assumeRole := func(r v1beta1.AssumeRole) string {
		var o stscreds.AssumeRoleOptions
		assumeRoleOptions(r)(&o)
		return o.RoleSessionName
	}
	cases := map[string]struct{ got, want string }{
		"WebIdentityDefault": {got: webIdentity(&v1beta1.WebIdentity{}), want: defaultRoleSessionName},
		"WebIdentityCustom":  {got: webIdentity(&v1beta1.WebIdentity{RoleSessionName: custom}), want: custom},
		"AssumeRoleDefault":  {got: assumeRole(v1beta1.AssumeRole{}), want: defaultRoleSessionName},
		"AssumeRoleCustom":   {got: assumeRole(v1beta1.AssumeRole{RoleSessionName: &custom}), want: custom},
	}
	for name, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s: RoleSessionName = %q, want %q", name, tc.got, tc.want)
		}
	}
}

// --- resolveRegionRef -------------------------------------------------------

func TestResolveRegionRef(t *testing.T) {
	f := &Function{log: logging.NewNopLogger()}

	t.Run("Spec", func(t *testing.T) {
		req := &fnv1.RunFunctionRequest{
			Observed: &fnv1.State{Composite: &fnv1.Resource{Resource: resource.MustStructJSON(
				`{"apiVersion":"example.io/v1alpha1","kind":"XAccount","metadata":{"name":"x"},"spec":{"region":"ap-south-1"}}`)}},
		}
		in := &v1beta1.Input{RegionRef: aws.String("spec.region")}
		if err := f.resolveRegionRef(req, in, &fnv1.RunFunctionResponse{}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if aws.ToString(in.Region) != "ap-south-1" {
			t.Errorf("region = %q, want ap-south-1", aws.ToString(in.Region))
		}
	})

	t.Run("Status", func(t *testing.T) {
		req := &fnv1.RunFunctionRequest{
			Observed: &fnv1.State{Composite: &fnv1.Resource{Resource: resource.MustStructJSON(
				`{"apiVersion":"example.io/v1alpha1","kind":"XAccount","metadata":{"name":"x"},"status":{"chosenRegion":"sa-east-1"}}`)}},
		}
		in := &v1beta1.Input{RegionRef: aws.String("status.chosenRegion")}
		if err := f.resolveRegionRef(req, in, &fnv1.RunFunctionResponse{}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if aws.ToString(in.Region) != "sa-east-1" {
			t.Errorf("region = %q, want sa-east-1", aws.ToString(in.Region))
		}
	})

	t.Run("Unrecognized", func(t *testing.T) {
		in := &v1beta1.Input{RegionRef: aws.String("bogus.x")}
		if err := f.resolveRegionRef(&fnv1.RunFunctionRequest{}, in, &fnv1.RunFunctionResponse{}); err == nil {
			t.Error("expected error for unrecognized regionRef prefix")
		}
	})

	t.Run("NoRef", func(t *testing.T) {
		in := &v1beta1.Input{}
		if err := f.resolveRegionRef(&fnv1.RunFunctionRequest{}, in, &fnv1.RunFunctionResponse{}); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if in.Region != nil {
			t.Error("region should remain unset")
		}
	})
}

// --- handler validation guards (no network) ---------------------------------

func TestHandlerValidationGuards(t *testing.T) {
	q := newQuery()
	ctx := context.Background()
	noRegion := aws.Config{} // empty region triggers the region-required guard

	cases := map[string]func() (any, error){
		"AZsNoRegion":         func() (any, error) { return q.describeAvailabilityZones(ctx, noRegion, &v1beta1.Input{}) },
		"ImagesNoRegion":      func() (any, error) { return q.describeImages(ctx, noRegion, &v1beta1.Input{}) },
		"QuotasNoRegion":      func() (any, error) { return q.listServiceQuotas(ctx, noRegion, &v1beta1.Input{}) },
		"GetQuotaNoRegion":    func() (any, error) { return q.getServiceQuota(ctx, noRegion, &v1beta1.Input{}) },
		"ListResNoRegion":     func() (any, error) { return q.listResources(ctx, noRegion, &v1beta1.Input{}) },
		"GetResNoRegion":      func() (any, error) { return q.getResources(ctx, noRegion, &v1beta1.Input{}) },
		"ImagesNoFilter":      func() (any, error) { return q.describeImages(ctx, stubCfg(&respStub{}), &v1beta1.Input{}) },
		"QuotasNoService":     func() (any, error) { return q.listServiceQuotas(ctx, stubCfg(&respStub{}), &v1beta1.Input{}) },
		"GetQuotaNoCodes":     func() (any, error) { return q.getServiceQuota(ctx, stubCfg(&respStub{}), &v1beta1.Input{}) },
		"ListResNoTypeName":   func() (any, error) { return q.listResources(ctx, stubCfg(&respStub{}), &v1beta1.Input{}) },
		"RouteTablesNoRegion": func() (any, error) { return q.describeRouteTables(ctx, noRegion, &v1beta1.Input{}) },
		"SubnetsNoRegion":     func() (any, error) { return q.describeSubnets(ctx, noRegion, &v1beta1.Input{}) },
		"SGRulesNoRegion":     func() (any, error) { return q.describeSecurityGroupRules(ctx, noRegion, &v1beta1.Input{}) },
		"SGsNoRegion":         func() (any, error) { return q.describeSecurityGroups(ctx, noRegion, &v1beta1.Input{}) },
		"SubnetsNoFilters": func() (any, error) {
			return q.describeSubnets(ctx, stubCfg(&respStub{}), &v1beta1.Input{})
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := call(); err == nil {
				t.Error("expected a validation error, got nil")
			}
		})
	}
}

// --- handlers with stubbed HTTP transport (projection + pagination) ---------

func TestGetCallerIdentity(t *testing.T) {
	body := `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">` +
		`<GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:user/test</Arn>` +
		`<UserId>AIDEXAMPLE</UserId><Account>123456789012</Account></GetCallerIdentityResult>` +
		`<ResponseMetadata><RequestId>req</RequestId></ResponseMetadata></GetCallerIdentityResponse>`
	got, err := newQuery().getCallerIdentity(context.Background(), stubCfg(&respStub{bodies: []string{body}, contentType: "text/xml"}), &v1beta1.Input{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := map[string]any{"account": "123456789012", "arn": "arn:aws:iam::123456789012:user/test", "userId": "AIDEXAMPLE"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
}

func TestDescribeRegions(t *testing.T) {
	body := `<DescribeRegionsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId>` +
		`<regionInfo><item><regionName>us-east-1</regionName><regionEndpoint>ec2.us-east-1.amazonaws.com</regionEndpoint><optInStatus>opt-in-not-required</optInStatus></item></regionInfo>` +
		`</DescribeRegionsResponse>`
	got, err := newQuery().describeRegions(context.Background(), stubCfg(&respStub{bodies: []string{body}, contentType: "text/xml"}), &v1beta1.Input{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []any{map[string]any{"name": "us-east-1", "endpoint": "ec2.us-east-1.amazonaws.com", "optInStatus": "opt-in-not-required"}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
}

func TestListServiceQuotasPaginates(t *testing.T) {
	page1 := `{"NextToken":"n","Quotas":[{"QuotaCode":"L-1","QuotaName":"VPCs","Value":5.0,"Unit":"None","Adjustable":true,"GlobalQuota":false}]}`
	page2 := `{"Quotas":[{"QuotaCode":"L-2","QuotaName":"EIPs","Value":10.0,"Unit":"None","Adjustable":false,"GlobalQuota":false}]}`
	in := &v1beta1.Input{Parameters: map[string]string{"serviceCode": "ec2"}}
	got, err := newQuery().listServiceQuotas(context.Background(), stubCfg(&respStub{bodies: []string{page1, page2}, contentType: "application/x-amz-json-1.1"}), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	list, ok := got.([]any)
	if !ok || len(list) != 2 {
		t.Fatalf("expected 2 quotas across 2 pages, got %#v", got)
	}
}

func TestGetResourcesPaginates(t *testing.T) {
	page1 := `{"PaginationToken":"tok","ResourceTagMappingList":[{"ResourceARN":"arn:a","Tags":[{"Key":"Environment","Value":"prod"}]}]}`
	page2 := `{"PaginationToken":"","ResourceTagMappingList":[{"ResourceARN":"arn:b","Tags":[]}]}`
	in := &v1beta1.Input{
		Parameters: map[string]string{"resourceTypeFilters": "ec2:subnet"},
		Filters:    []v1beta1.Filter{{Name: "Environment", Values: []string{"prod"}}},
	}
	stub := &respStub{
		bodies:      []string{cborBody(t, page1), cborBody(t, page2)},
		contentType: "application/cbor",
		headers:     map[string]string{"Smithy-Protocol": "rpc-v2-cbor"},
	}
	// The Tagging API client speaks Smithy RPC v2 CBOR since resourcegroupstaggingapi v1.42.0.
	got, err := newQuery().getResources(context.Background(), stubCfg(stub), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []any{
		map[string]any{"arn": "arn:a", "tags": map[string]any{"Environment": "prod"}},
		map[string]any{"arn": "arn:b", "tags": map[string]any{}},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
	if len(stub.requests) != 2 {
		t.Fatalf("expected 2 GetResources calls, got %d", len(stub.requests))
	}
	// Request bodies are RPC v2 CBOR: decode them and compare the GetResources input field by field.
	wantReqs := []cbor.Value{
		cbor.Map{
			"ResourceTypeFilters": cbor.List{cbor.String("ec2:subnet")},
			"TagFilters":          cbor.List{cbor.Map{"Key": cbor.String("Environment"), "Values": cbor.List{cbor.String("prod")}}},
		},
		cbor.Map{
			"PaginationToken":     cbor.String("tok"),
			"ResourceTypeFilters": cbor.List{cbor.String("ec2:subnet")},
			"TagFilters":          cbor.List{cbor.Map{"Key": cbor.String("Environment"), "Values": cbor.List{cbor.String("prod")}}},
		},
	}
	for i, r := range stub.requests {
		gotReq, err := cbor.Decode([]byte(r))
		if err != nil {
			t.Fatalf("request %d is not CBOR: %v", i, err)
		}
		if diff := cmp.Diff(wantReqs[i], gotReq); diff != "" {
			t.Errorf("request %d -want +got:\n%s", i, diff)
		}
	}
}

// TestListResourcesFiltersClientSide uses hydrate=false so the client-side
// filter runs against the list properties directly (no GetResource calls).
func TestListResourcesFiltersClientSide(t *testing.T) {
	body := `{"TypeName":"AWS::EC2::VPC","ResourceDescriptions":[` +
		`{"Identifier":"vpc-1","Properties":"{\"VpcId\":\"vpc-1\",\"Tags\":[{\"Key\":\"Environment\",\"Value\":\"prod\"}]}"},` +
		`{"Identifier":"vpc-2","Properties":"{\"VpcId\":\"vpc-2\",\"Tags\":[{\"Key\":\"Environment\",\"Value\":\"dev\"}]}"}` +
		`]}`
	in := &v1beta1.Input{
		Parameters: map[string]string{"typeName": "AWS::EC2::VPC", "hydrate": "false"},
		Filters:    []v1beta1.Filter{{Name: "tag:Environment", Values: []string{"prod"}}},
	}
	got, err := newQuery().listResources(context.Background(), stubCfg(&respStub{bodies: []string{body}, contentType: "application/x-amz-json-1.0"}), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	list, ok := got.([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("expected 1 VPC after client-side tag filter, got %#v", got)
	}
	m := list[0].(map[string]any)
	if m["identifier"] != "vpc-1" {
		t.Errorf("identifier = %v, want vpc-1", m["identifier"])
	}
	props, ok := m["properties"].(map[string]any)
	if !ok || props["VpcId"] != "vpc-1" {
		t.Errorf("properties = %#v, want VpcId vpc-1", m["properties"])
	}
}

// TestListResourcesHydrates covers the default path: ListResources returns only
// the identifier, then GetResource hydrates the full model (incl. Tags), which
// the client-side filter then matches.
func TestListResourcesHydrates(t *testing.T) {
	listBody := `{"TypeName":"AWS::EC2::VPC","ResourceDescriptions":[{"Identifier":"vpc-1","Properties":"{\"VpcId\":\"vpc-1\"}"}]}`
	getBody := `{"TypeName":"AWS::EC2::VPC","ResourceDescription":{"Identifier":"vpc-1","Properties":"{\"VpcId\":\"vpc-1\",\"CidrBlock\":\"10.0.0.0/24\",\"Tags\":[{\"Key\":\"Environment\",\"Value\":\"prod\"}]}"}}`
	in := &v1beta1.Input{
		Parameters: map[string]string{"typeName": "AWS::EC2::VPC"}, // hydrate defaults to true
		Filters:    []v1beta1.Filter{{Name: "tag:Environment", Values: []string{"prod"}}},
	}
	// First HTTP call = ListResources, subsequent = GetResource (last repeats).
	stub := &respStub{bodies: []string{listBody, getBody}, contentType: "application/x-amz-json-1.0"}
	got, err := newQuery().listResources(context.Background(), stubCfg(stub), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	list, ok := got.([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("expected 1 hydrated VPC, got %#v", got)
	}
	props := list[0].(map[string]any)["properties"].(map[string]any)
	if props["CidrBlock"] != "10.0.0.0/24" {
		t.Errorf("expected hydrated CidrBlock, got %#v", props)
	}
}

func TestDescribeImages(t *testing.T) {
	body := `<DescribeImagesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId>` +
		`<imagesSet><item><imageId>ami-1</imageId><name>ubuntu</name><imageOwnerId>099720109477</imageOwnerId>` +
		`<creationDate>2024-01-01T00:00:00.000Z</creationDate><architecture>x86_64</architecture>` +
		`<imageState>available</imageState><rootDeviceType>ebs</rootDeviceType><description>desc</description></item></imagesSet>` +
		`</DescribeImagesResponse>`
	in := &v1beta1.Input{Parameters: map[string]string{"owners": "099720109477"}}
	got, err := newQuery().describeImages(context.Background(), stubCfg(&respStub{bodies: []string{body}, contentType: "text/xml"}), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []any{map[string]any{
		"imageId": "ami-1", "name": "ubuntu", "ownerId": "099720109477",
		"creationDate": "2024-01-01T00:00:00.000Z", "architecture": "x86_64",
		"state": "available", "rootDeviceType": "ebs", "description": "desc",
	}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
}

// --- Direct EC2 describes ---------------------------------------------------

const (
	routeTablesPage1 = `<DescribeRouteTablesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId>` +
		`<routeTableSet><item><routeTableId>rtb-1</routeTableId><vpcId>vpc-1</vpcId><ownerId>123456789012</ownerId>` +
		`<associationSet><item><routeTableAssociationId>rtbassoc-main</routeTableAssociationId><routeTableId>rtb-1</routeTableId>` +
		`<main>true</main><associationState><state>associated</state></associationState></item></associationSet>` +
		`<routeSet><item><destinationCidrBlock>10.0.0.0/16</destinationCidrBlock><gatewayId>local</gatewayId>` +
		`<origin>CreateRouteTable</origin><state>active</state></item></routeSet>` +
		`<tagSet><item><key>Name</key><value>main</value></item></tagSet></item></routeTableSet>` +
		`<nextToken>tok</nextToken></DescribeRouteTablesResponse>`

	routeTablesPage2 = `<DescribeRouteTablesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId>` +
		`<routeTableSet><item><routeTableId>rtb-2</routeTableId><vpcId>vpc-1</vpcId><ownerId>123456789012</ownerId>` +
		`<associationSet><item><routeTableAssociationId>rtbassoc-2</routeTableAssociationId><routeTableId>rtb-2</routeTableId>` +
		`<subnetId>subnet-1</subnetId><main>false</main><associationState><state>associated</state></associationState>` +
		`</item></associationSet><routeSet/><tagSet/></item></routeTableSet></DescribeRouteTablesResponse>`

	subnetsBody = `<DescribeSubnetsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId>` +
		`<subnetSet><item><subnetId>subnet-1</subnetId>` +
		`<subnetArn>arn:aws:ec2:eu-central-1:123456789012:subnet/subnet-1</subnetArn>` +
		`<vpcId>vpc-1</vpcId><ownerId>123456789012</ownerId><availabilityZone>eu-central-1a</availabilityZone>` +
		`<availabilityZoneId>euc1-az2</availabilityZoneId><cidrBlock>10.0.1.0/24</cidrBlock><state>available</state>` +
		`<defaultForAz>false</defaultForAz><mapPublicIpOnLaunch>true</mapPublicIpOnLaunch>` +
		`<availableIpAddressCount>250</availableIpAddressCount>` +
		`<tagSet><item><key>Name</key><value>public-a</value></item></tagSet></item></subnetSet></DescribeSubnetsResponse>`

	securityGroupRulesBody = `<DescribeSecurityGroupRulesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId>` +
		`<securityGroupRuleSet><item><securityGroupRuleId>sgr-1</securityGroupRuleId><groupId>sg-1</groupId>` +
		`<securityGroupRuleArn>arn:aws:ec2:eu-central-1:123456789012:security-group-rule/sgr-1</securityGroupRuleArn>` +
		`<groupOwnerId>123456789012</groupOwnerId><isEgress>false</isEgress><ipProtocol>tcp</ipProtocol>` +
		`<fromPort>443</fromPort><toPort>443</toPort><cidrIpv4>0.0.0.0/0</cidrIpv4><description>https</description>` +
		`<tagSet><item><key>Name</key><value>ingress</value></item></tagSet></item>` +
		`<item><securityGroupRuleId>sgr-2</securityGroupRuleId><groupId>sg-1</groupId><groupOwnerId>123456789012</groupOwnerId>` +
		`<isEgress>true</isEgress><ipProtocol>-1</ipProtocol><fromPort>-1</fromPort><toPort>-1</toPort>` +
		`<referencedGroupInfo><groupId>sg-2</groupId></referencedGroupInfo></item>` +
		`<item><securityGroupRuleId>sgr-3</securityGroupRuleId><groupId>sg-1</groupId><groupOwnerId>123456789012</groupOwnerId>` +
		`<isEgress>false</isEgress><ipProtocol>icmp</ipProtocol><prefixListId>pl-1</prefixListId>` +
		`</item></securityGroupRuleSet></DescribeSecurityGroupRulesResponse>`

	securityGroupsPage1 = `<DescribeSecurityGroupsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId>` +
		`<securityGroupInfo><item><groupId>sg-1</groupId><groupName>default</groupName>` +
		`<groupDescription>default VPC security group</groupDescription><vpcId>vpc-1</vpcId>` +
		`<ownerId>123456789012</ownerId>` +
		`<securityGroupArn>arn:aws:ec2:eu-central-1:123456789012:security-group/sg-1</securityGroupArn>` +
		// Inline rules the SDK deserializes but the projection drops on purpose.
		`<ipPermissions><item><ipProtocol>tcp</ipProtocol><fromPort>443</fromPort><toPort>443</toPort>` +
		`<ipRanges><item><cidrIp>0.0.0.0/0</cidrIp></item></ipRanges></item></ipPermissions>` +
		`<tagSet/></item></securityGroupInfo>` +
		`<nextToken>tok</nextToken></DescribeSecurityGroupsResponse>`

	securityGroupsPage2 = `<DescribeSecurityGroupsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId>` +
		`<securityGroupInfo><item><groupId>sg-2</groupId><groupName>app</groupName>` +
		`<groupDescription>app tier</groupDescription><vpcId>vpc-1</vpcId><ownerId>123456789012</ownerId>` +
		`<securityGroupArn>arn:aws:ec2:eu-central-1:123456789012:security-group/sg-2</securityGroupArn>` +
		`<tagSet><item><key>Name</key><value>app</value></item></tagSet>` +
		`</item></securityGroupInfo></DescribeSecurityGroupsResponse>`
)

// ec2QueryTypes are the direct EC2 describes that share the ec2Client guard
// (region and filters required).
var ec2QueryTypes = []string{"DescribeRouteTables", "DescribeSubnets", "DescribeSecurityGroups", "DescribeSecurityGroupRules"}

// ec2Input builds an input for one query type with a filter that query type
// actually supports. This is not cosmetic: DescribeSecurityGroupRules accepts
// only group-id, security-group-rule-id and tag:<key>, and an unrecognised
// filter NAME is fatal - so a shared "vpc-id" would put a request on the wire
// that AWS rejects, while respStub's canned body made the suite pass anyway.
func ec2Input(queryType string) *v1beta1.Input {
	name, value := "vpc-id", "vpc-1"
	if queryType == "DescribeSecurityGroupRules" {
		name, value = "group-id", "sg-1"
	}
	return &v1beta1.Input{Filters: []v1beta1.Filter{{Name: name, Values: []string{value}}}}
}

// TestEc2Dispatches proves each direct EC2 describe is registered under
// its own queryType and reaches its own describe call. An unsupported value no
// longer needs a runtime case: queryType is CRD-enum validated, so a typo is
// rejected at admission instead of aborting a composition at reconcile.
func TestEc2Dispatches(t *testing.T) {
	cases := map[string]string{
		"DescribeRouteTables":        routeTablesPage2,
		"DescribeSubnets":            subnetsBody,
		"DescribeSecurityGroupRules": securityGroupRulesBody,
		"DescribeSecurityGroups":     securityGroupsPage2,
	}
	for queryType, body := range cases {
		t.Run(queryType, func(t *testing.T) {
			h := newQuery().registry()[queryType]
			if h == nil {
				t.Fatalf("%s is not wired into the handler registry", queryType)
			}
			got, err := h(context.Background(),
				stubCfg(&respStub{bodies: []string{body}, contentType: "text/xml"}), ec2Input(queryType))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			list, ok := got.([]any)
			if !ok || len(list) == 0 {
				t.Fatalf("expected a non-empty list, got %#v", got)
			}
		})
	}
}

// TestEc2FilterGuard pins the must-filter guard. These calls are
// paginated and unbounded, so an empty filter set would page a whole region
// into XR status. It is reachable without a typo: toFilters returns a non-nil
// empty slice, so a filtersRef resolving to [] arrives with len 0.
func TestEc2FilterGuard(t *testing.T) {
	for _, queryType := range ec2QueryTypes {
		t.Run(queryType, func(t *testing.T) {
			h := newQuery().registry()[queryType]
			_, err := h(context.Background(), stubCfg(&respStub{}), &v1beta1.Input{})
			if err == nil {
				t.Fatal("expected the filter guard to reject an empty filter set")
			}
			if !strings.Contains(err.Error(), "requires filters") {
				t.Errorf("expected the filter guard, got: %v", err)
			}
		})
	}
}

// TestEc2RouteTablesPaginates covers the projection (associations, incl.
// the main association ID) across two pages.
func TestEc2RouteTablesPaginates(t *testing.T) {
	stub := &respStub{bodies: []string{routeTablesPage1, routeTablesPage2}, contentType: "text/xml"}
	got, err := newQuery().describeRouteTables(context.Background(), stubCfg(stub), ec2Input("DescribeRouteTables"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []any{
		map[string]any{
			"routeTableId": "rtb-1", "vpcId": "vpc-1", "ownerId": "123456789012",
			"associations": []any{map[string]any{
				"routeTableAssociationId": "rtbassoc-main", "routeTableId": "rtb-1",
				"subnetId": "", "gatewayId": "", "main": true, "state": "associated",
			}},
			"routes": []any{map[string]any{
				"destinationCidrBlock": "10.0.0.0/16", "destinationIpv6CidrBlock": "",
				"destinationPrefixListId": "", "carrierGatewayId": "", "coreNetworkArn": "",
				"egressOnlyInternetGatewayId": "", "gatewayId": "local", "instanceId": "",
				"localGatewayId": "", "natGatewayId": "", "networkInterfaceId": "",
				"transitGatewayId": "", "vpcPeeringConnectionId": "",
				"origin": "CreateRouteTable", "state": "active",
			}},
			"tags": map[string]any{"Name": "main"},
		},
		map[string]any{
			"routeTableId": "rtb-2", "vpcId": "vpc-1", "ownerId": "123456789012",
			"associations": []any{map[string]any{
				"routeTableAssociationId": "rtbassoc-2", "routeTableId": "rtb-2",
				"subnetId": "subnet-1", "gatewayId": "", "main": false, "state": "associated",
			}},
			"routes": []any{},
			"tags":   map[string]any{},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
	if len(stub.requests) != 2 {
		t.Fatalf("expected 2 requests (one per page), got %d", len(stub.requests))
	}
	// vpc-id must go server-side - that is the whole point over ListResources.
	if len(stub.requests) == 0 {
		t.Fatal("no request recorded")
	}
	if !strings.Contains(stub.requests[0], "Filter.1.Name=vpc-id") {
		t.Errorf("vpc-id filter not sent server-side: %s", stub.requests[0])
	}
}

// Isolates the region guard: the shared guards table only asserts err != nil,
// which the SDK's endpoint-resolution error satisfies on its own. DescribeKey
// and ListCertificates share the guard; it runs before their own validation.
func TestEc2RegionGuard(t *testing.T) {
	for _, queryType := range append([]string{"DescribeKey", "ListCertificates"}, ec2QueryTypes...) {
		t.Run(queryType, func(t *testing.T) {
			h := newQuery().registry()[queryType]
			_, err := h(context.Background(), aws.Config{}, ec2Input(queryType))
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if !strings.Contains(err.Error(), "requires a region") {
				t.Errorf("expected the region guard, got: %v", err)
			}
		})
	}
}

// TestEc2APIError pins that an AWS-side failure - typically a missing
// ec2:Describe* permission - surfaces wrapped with the operation name and the
// AWS error code, rather than as an empty result written to the XR.
func TestEc2APIError(t *testing.T) {
	const body = `<Response><Errors><Error><Code>UnauthorizedOperation</Code>` +
		`<Message>You are not authorized to perform this operation.</Message></Error></Errors>` +
		`<RequestID>r</RequestID></Response>`
	for _, queryType := range ec2QueryTypes {
		t.Run(queryType, func(t *testing.T) {
			stub := &respStub{bodies: []string{body}, contentType: "text/xml", status: http.StatusForbidden}
			got, err := newQuery().registry()[queryType](context.Background(), stubCfg(stub), ec2Input(queryType))
			if err == nil {
				t.Fatalf("expected an error, got result %#v", got)
			}
			for _, want := range []string{queryType + " failed", "UnauthorizedOperation"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("expected %q in error, got: %v", want, err)
				}
			}
		})
	}
}

func TestEc2Subnets(t *testing.T) {
	stub := &respStub{bodies: []string{subnetsBody}, contentType: "text/xml"}
	got, err := newQuery().describeSubnets(context.Background(), stubCfg(stub), ec2Input("DescribeSubnets"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []any{map[string]any{
		"subnetId": "subnet-1", "subnetArn": "arn:aws:ec2:eu-central-1:123456789012:subnet/subnet-1",
		"vpcId": "vpc-1", "ownerId": "123456789012", "availabilityZone": "eu-central-1a",
		"availabilityZoneId": "euc1-az2", "cidrBlock": "10.0.1.0/24", "state": "available",
		"defaultForAz": false, "mapPublicIpOnLaunch": true, "availableIpAddressCount": int64(250),
		// Always projected, so an IPv6-only subnet is distinguishable from a
		// projection failure. This fixture is IPv4-only, hence the empty set.
		"ipv6Native": false, "ipv6CidrBlockAssociationSet": []any{},
		"tags": map[string]any{"Name": "public-a"},
	}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
	if len(stub.requests) == 0 {
		t.Fatal("no request recorded")
	}
	if !strings.Contains(stub.requests[0], "Filter.1.Name=vpc-id") {
		t.Errorf("filter not sent server-side: %s", stub.requests[0])
	}
}

// Optional keys: referencedGroupId only for group references, ports only when
// on the wire - a live all-protocol rule reports -1/-1, not nothing.
func TestEc2SecurityGroupRules(t *testing.T) {
	stub := &respStub{bodies: []string{securityGroupRulesBody}, contentType: "text/xml"}
	got, err := newQuery().describeSecurityGroupRules(context.Background(), stubCfg(stub), ec2Input("DescribeSecurityGroupRules"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []any{
		map[string]any{
			"securityGroupRuleId":  "sgr-1",
			"securityGroupRuleArn": "arn:aws:ec2:eu-central-1:123456789012:security-group-rule/sgr-1",
			"groupId":              "sg-1", "groupOwnerId": "123456789012",
			"isEgress": false, "ipProtocol": "tcp", "fromPort": int64(443), "toPort": int64(443),
			"cidrIpv4": "0.0.0.0/0", "cidrIpv6": "", "prefixListId": "", "description": "https",
			"tags": map[string]any{"Name": "ingress"},
		},
		map[string]any{
			"securityGroupRuleId": "sgr-2", "securityGroupRuleArn": "",
			"groupId": "sg-1", "groupOwnerId": "123456789012",
			"isEgress": true, "ipProtocol": "-1", "fromPort": int64(-1), "toPort": int64(-1),
			"cidrIpv4": "", "cidrIpv6": "",
			"prefixListId": "", "description": "", "referencedGroupId": "sg-2",
			// Kept alongside the id so a cross-account reference is not
			// mistaken for a local group. Empty in this fixture.
			"referencedGroupUserId": "", "referencedGroupVpcId": "",
			"tags": map[string]any{},
		},
		map[string]any{
			"securityGroupRuleId": "sgr-3", "securityGroupRuleArn": "",
			"groupId": "sg-1", "groupOwnerId": "123456789012",
			"isEgress": false, "ipProtocol": "icmp", "cidrIpv4": "", "cidrIpv6": "",
			"prefixListId": "pl-1", "description": "", "tags": map[string]any{},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
	if len(stub.requests) == 0 {
		t.Fatal("no request recorded")
	}
	if !strings.Contains(stub.requests[0], "Filter.1.Name=group-id") {
		t.Errorf("filter not sent server-side: %s", stub.requests[0])
	}
}

// TestEc2SecurityGroups pins the group-level projection across two pages.
// ipPermissions/ipPermissionsEgress are deliberately NOT projected: they carry
// no securityGroupRuleId, so an individual rule in them is not addressable and
// DescribeSecurityGroupRules owns rule-level data. Page 1 carries an inbound
// rule so that omission stays pinned rather than accidental.
func TestEc2SecurityGroups(t *testing.T) {
	stub := &respStub{bodies: []string{securityGroupsPage1, securityGroupsPage2}, contentType: "text/xml"}
	got, err := newQuery().describeSecurityGroups(context.Background(), stubCfg(stub), ec2Input("DescribeSecurityGroups"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []any{
		map[string]any{
			"groupId": "sg-1", "groupName": "default", "description": "default VPC security group",
			"securityGroupArn": "arn:aws:ec2:eu-central-1:123456789012:security-group/sg-1",
			"vpcId":            "vpc-1", "ownerId": "123456789012", "tags": map[string]any{},
		},
		map[string]any{
			"groupId": "sg-2", "groupName": "app", "description": "app tier",
			"securityGroupArn": "arn:aws:ec2:eu-central-1:123456789012:security-group/sg-2",
			"vpcId":            "vpc-1", "ownerId": "123456789012", "tags": map[string]any{"Name": "app"},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
	if len(stub.requests) != 2 {
		t.Fatalf("expected 2 requests (one per page), got %d", len(stub.requests))
	}
	// Unlike DescribeSecurityGroupRules, this operation does accept vpc-id, and
	// that is the reason it exists: it is the only way to get from a VPC to its
	// groups server-side.
	if !strings.Contains(stub.requests[0], "Filter.1.Name=vpc-id") {
		t.Errorf("vpc-id filter not sent server-side: %s", stub.requests[0])
	}
}

func TestEc2TagsToMap(t *testing.T) {
	got := ec2TagsToMap([]ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("x")}})
	if diff := cmp.Diff(map[string]any{"Name": "x"}, got); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
	if diff := cmp.Diff(map[string]any{}, ec2TagsToMap(nil)); diff != "" {
		t.Errorf("ec2TagsToMap(nil) should be an empty map:\n%s", diff)
	}
}

func TestPutInt32(t *testing.T) {
	m := map[string]any{}
	putInt32(m, "set", aws.Int32(7))
	putInt32(m, "unset", nil)
	if diff := cmp.Diff(map[string]any{"set": int64(7)}, m); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
}

// --- KMS and ACM ------------------------------------------------------------

const (
	describeKeyBody = `{"KeyMetadata":{"AWSAccountId":"123456789012","KeyId":"1234abcd-12ab-34cd-56ef-1234567890ab",` +
		`"Arn":"arn:aws:kms:eu-central-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab",` +
		`"CreationDate":1700000000,"Enabled":true,"Description":"EKS secrets","KeyUsage":"ENCRYPT_DECRYPT",` +
		`"KeyState":"Enabled","Origin":"AWS_KMS","KeyManager":"CUSTOMER","KeySpec":"SYMMETRIC_DEFAULT"}}`

	// Page 1 holds the oldest wildcard certificate and one for another domain;
	// page 2 holds its renewal (newer notAfter) and an apex certificate whose
	// notAfter ties with the oldest one but whose ARN sorts lower, so only the
	// ARN tie-break puts it first.
	certificatesPage1 = `{"NextToken":"tok","CertificateSummaryList":[` +
		`{"CertificateArn":"arn:aws:acm:eu-central-1:123456789012:certificate/e","DomainName":"*.example.com",` +
		`"Status":"ISSUED","Type":"AMAZON_ISSUED","KeyAlgorithm":"RSA-2048","InUse":true,"NotBefore":1700000000,"NotAfter":1730000000},` +
		`{"CertificateArn":"arn:aws:acm:eu-central-1:123456789012:certificate/b","DomainName":"api.example.org",` +
		`"Status":"ISSUED","Type":"AMAZON_ISSUED","KeyAlgorithm":"RSA-2048","InUse":false,"NotBefore":1700000000,"NotAfter":1740000000},` +
		`{"CertificateArn":"arn:aws:acm:eu-central-1:123456789012:certificate/a","DomainName":"*.example.com",` +
		`"Status":"ISSUED","Type":"AMAZON_ISSUED","KeyAlgorithm":"RSA-2048","InUse":false,"NotBefore":1690000000,"NotAfter":1720000000},` +
		`{"CertificateArn":"arn:aws:acm:eu-central-1:123456789012:certificate/f","DomainName":"api.example.com",` +
		`"Status":"ISSUED","Type":"AMAZON_ISSUED","KeyAlgorithm":"RSA-2048","InUse":false,"NotBefore":1700000000,"NotAfter":1760000000}]}`
	certificatesPage2 = `{"CertificateSummaryList":[` +
		`{"CertificateArn":"arn:aws:acm:eu-central-1:123456789012:certificate/d","DomainName":"example.com",` +
		`"Status":"ISSUED","Type":"IMPORTED","KeyAlgorithm":"RSA-2048","InUse":false,"NotBefore":1700000000,"NotAfter":1730000000},` +
		`{"CertificateArn":"arn:aws:acm:eu-central-1:123456789012:certificate/c","DomainName":"*.example.com",` +
		`"Status":"ISSUED","Type":"AMAZON_ISSUED","KeyAlgorithm":"EC-prime256v1","InUse":false,"NotBefore":1720000000,"NotAfter":1750000000}]}`
)

func jsonStub(bodies ...string) *respStub {
	return &respStub{bodies: bodies, contentType: "application/x-amz-json-1.1"}
}

// TestDescribeKey resolves an alias name to the key's metadata, notably its ARN.
// The keyId is trimmed, as a parametersRef to a ConfigMap value can carry a
// trailing newline.
func TestDescribeKey(t *testing.T) {
	stub := jsonStub(describeKeyBody)
	in := &v1beta1.Input{Parameters: map[string]string{"keyId": " alias/platform/eks\n"}}
	got, err := newQuery().registry()["DescribeKey"](context.Background(), stubCfg(stub), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := map[string]any{
		"keyId":    "1234abcd-12ab-34cd-56ef-1234567890ab",
		"arn":      "arn:aws:kms:eu-central-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab",
		"keyState": "Enabled", "enabled": true, "keyManager": "CUSTOMER", "keyUsage": "ENCRYPT_DECRYPT",
		"keySpec": "SYMMETRIC_DEFAULT", "description": "EKS secrets", "creationDate": "2023-11-14T22:13:20Z",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
	if len(stub.requests) != 1 || !strings.Contains(stub.requests[0], `"KeyId":"alias/platform/eks"`) {
		t.Errorf("alias not sent as KeyId: %v", stub.requests)
	}
}

// TestDescribeKeyRequiresKeyID: without a keyId there is nothing to describe,
// so a missing or empty one is fatal and names the parameter.
func TestDescribeKeyRequiresKeyID(t *testing.T) {
	for name, params := range map[string]map[string]string{"Missing": nil, "Empty": {"keyId": ""}, "Blank": {"keyId": " \n"}} {
		t.Run(name, func(t *testing.T) {
			stub := jsonStub(describeKeyBody)
			_, err := newQuery().describeKey(context.Background(), stubCfg(stub), &v1beta1.Input{Parameters: params})
			if err == nil || !strings.Contains(err.Error(), "parameters.keyId") {
				t.Errorf("expected an error naming parameters.keyId, got: %v", err)
			}
			if len(stub.requests) != 0 {
				t.Errorf("expected no AWS call, got %d", len(stub.requests))
			}
		})
	}
}

// TestListCertificates reads every page, keeps only exact domainName matches
// (values OR'd, case-insensitive, trailing dot ignored), and sorts newest
// notAfter first, ties by ARN. The oldest match (a) sorts first by ARN and
// api.example.com is a non-match under *.example.com, so an ARN-only sort or a
// suffix/wildcard match fails.
func TestListCertificates(t *testing.T) {
	stub := jsonStub(certificatesPage1, certificatesPage2)
	in := &v1beta1.Input{Filters: []v1beta1.Filter{{Name: "domainName", Values: []string{"*.Example.COM", "example.com."}}}}
	got, err := newQuery().registry()["ListCertificates"](context.Background(), stubCfg(stub), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cert := func(id, domain, typ, alg string, inUse bool, notBefore, notAfter string) map[string]any {
		return map[string]any{
			"certificateArn": "arn:aws:acm:eu-central-1:123456789012:certificate/" + id, "domainName": domain,
			"status": "ISSUED", "type": typ, "keyAlgorithm": alg, "inUse": inUse, "notBefore": notBefore, "notAfter": notAfter,
		}
	}
	want := []any{
		cert("c", "*.example.com", "AMAZON_ISSUED", "EC-prime256v1", false, "2024-07-03T09:46:40Z", "2025-06-15T15:06:40Z"),
		cert("d", "example.com", "IMPORTED", "RSA-2048", false, "2023-11-14T22:13:20Z", "2024-10-27T03:33:20Z"),
		cert("e", "*.example.com", "AMAZON_ISSUED", "RSA-2048", true, "2023-11-14T22:13:20Z", "2024-10-27T03:33:20Z"),
		cert("a", "*.example.com", "AMAZON_ISSUED", "RSA-2048", false, "2023-07-22T04:26:40Z", "2024-07-03T09:46:40Z"),
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("-want +got:\n%s", diff)
	}
	if len(stub.requests) != 2 || !strings.Contains(stub.requests[1], `"NextToken":"tok"`) {
		t.Errorf("expected a second request carrying NextToken, got: %v", stub.requests)
	}
}

// TestListCertificatesRequest pins what goes server-side: ISSUED and every key
// type by default (ACM's own default silently drops all but RSA_1024/RSA_2048),
// narrowed by parameters.statuses / parameters.keyTypes.
func TestListCertificatesRequest(t *testing.T) {
	// Derived from the SDK enum, which may grow: the point is that every key
	// type is sent, not ACM's RSA-only default.
	keyTypes := acmtypes.KeyAlgorithm("").Values()
	allKeyTypes := make([]any, 0, len(keyTypes))
	for _, k := range keyTypes {
		allKeyTypes = append(allKeyTypes, string(k))
	}
	cases := map[string]struct {
		params map[string]string
		want   map[string]any
	}{
		"Defaults": {want: map[string]any{
			"CertificateStatuses": []any{"ISSUED"}, "Includes": map[string]any{"keyTypes": allKeyTypes},
		}},
		"Narrowed": {
			params: map[string]string{"statuses": "ISSUED, PENDING_VALIDATION", "keyTypes": "EC_prime256v1"},
			want: map[string]any{
				"CertificateStatuses": []any{"ISSUED", "PENDING_VALIDATION"}, "Includes": map[string]any{"keyTypes": []any{"EC_prime256v1"}},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stub := jsonStub(`{"CertificateSummaryList":[]}`)
			if _, err := newQuery().listCertificates(context.Background(), stubCfg(stub), &v1beta1.Input{Parameters: tc.params, Filters: []v1beta1.Filter{{Name: "domainName", Values: []string{"example.com"}}}}); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(stub.requests) != 1 {
				t.Fatalf("expected 1 request, got %d", len(stub.requests))
			}
			got := map[string]any{}
			if err := json.Unmarshal([]byte(stub.requests[0]), &got); err != nil {
				t.Fatalf("request is not JSON: %v", err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("-want +got:\n%s", diff)
			}
		})
	}
}

// TestListCertificatesRejectsUnknownFilter: domainName is the only filter, so
// any other name (e.g. the EC2-style "domain-name") is fatal, not ignored.
func TestListCertificatesRejectsUnknownFilter(t *testing.T) {
	stub := jsonStub(`{"CertificateSummaryList":[]}`)
	in := &v1beta1.Input{Filters: []v1beta1.Filter{{Name: "domain-name", Values: []string{"*.example.com"}}}}
	_, err := newQuery().listCertificates(context.Background(), stubCfg(stub), in)
	if err == nil || !strings.Contains(err.Error(), `"domain-name"`) {
		t.Errorf("expected an error naming the unsupported filter, got: %v", err)
	}
	if len(stub.requests) != 0 {
		t.Errorf("expected no AWS call, got %d", len(stub.requests))
	}
}

// TestKMSACMRejectInput: input that would silently widen or skew the query is
// fatal before any AWS call - DescribeKey takes no filters, ListCertificates
// needs a domainName filter and only statuses and key types ACM knows.
func TestKMSACMRejectInput(t *testing.T) {
	domain := []v1beta1.Filter{{Name: "domainName", Values: []string{"example.com"}}}
	cases := map[string]struct {
		queryType string
		in        *v1beta1.Input
		want      string
	}{
		"DescribeKeyFilters": {queryType: "DescribeKey", in: &v1beta1.Input{
			Parameters: map[string]string{"keyId": "alias/platform/eks"},
			Filters:    []v1beta1.Filter{{Name: "keyState", Values: []string{"Enabled"}}},
		}, want: "does not support filters"},
		"ListCertificatesNoFilter":    {queryType: "ListCertificates", in: &v1beta1.Input{}, want: "requires a domainName filter"},
		"ListCertificatesEmptyFilter": {queryType: "ListCertificates", in: &v1beta1.Input{Filters: []v1beta1.Filter{}}, want: "requires a domainName filter"},
		"ListCertificatesKeyType": {queryType: "ListCertificates", in: &v1beta1.Input{
			Parameters: map[string]string{"keyTypes": "RSA-2048"}, Filters: domain,
		}, want: `"RSA-2048"`},
		"ListCertificatesStatus": {queryType: "ListCertificates", in: &v1beta1.Input{
			Parameters: map[string]string{"statuses": "ISSUED,issued"}, Filters: domain,
		}, want: `"issued"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stub := jsonStub(describeKeyBody)
			_, err := newQuery().registry()[tc.queryType](context.Background(), stubCfg(stub), tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("expected an error containing %q, got: %v", tc.want, err)
			}
			if len(stub.requests) != 0 {
				t.Errorf("expected no AWS call, got %d", len(stub.requests))
			}
		})
	}
}

// TestKMSACMAPIError pins that an AWS-side failure surfaces wrapped with the
// operation name (and, for DescribeKey, the keyId) and the AWS error code.
func TestKMSACMAPIError(t *testing.T) {
	cases := map[string]struct {
		in   *v1beta1.Input
		code string
		want string
	}{
		"DescribeKey":      {in: &v1beta1.Input{Parameters: map[string]string{"keyId": "alias/platform/eks"}}, code: "NotFoundException", want: "DescribeKey alias/platform/eks failed"},
		"ListCertificates": {in: &v1beta1.Input{Filters: []v1beta1.Filter{{Name: "domainName", Values: []string{"example.com"}}}}, code: "AccessDeniedException", want: "ListCertificates failed"},
	}
	for queryType, tc := range cases {
		t.Run(queryType, func(t *testing.T) {
			stub := jsonStub(fmt.Sprintf(`{"__type":%q,"message":"denied"}`, tc.code))
			stub.status = http.StatusBadRequest
			got, err := newQuery().registry()[queryType](context.Background(), stubCfg(stub), tc.in)
			if err == nil {
				t.Fatalf("expected an error, got result %#v", got)
			}
			for _, want := range []string{tc.want, tc.code} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("expected %q in error, got: %v", want, err)
				}
			}
		})
	}
}

// TestRunFunctionKMSACMTargets runs the real handlers through RunFunction into
// status and context targets (keyId via parametersRef). queryIntervalMinutes
// applies to status targets only: the single DescribeKey object gets a
// lastQueryTime field, the ListCertificates list a trailing {lastQueryTime}.
func TestRunFunctionKMSACMTargets(t *testing.T) {
	bodies := map[string]string{"DescribeKey": describeKeyBody, "ListCertificates": certificatesPage2}
	f := &Function{log: logging.NewNopLogger(), awsQuery: &MockAWSQuery{fn: func(ctx context.Context, _ map[string][]byte, in *v1beta1.Input) (any, error) {
		return newQuery().registry()[in.QueryType](ctx, stubCfg(jsonStub(bodies[in.QueryType])), in)
	}}}
	const keyARN = "arn:aws:kms:eu-central-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	const certARN = "arn:aws:acm:eu-central-1:123456789012:certificate/c"
	cases := map[string]struct{ queryType, target, field, want string }{
		"DescribeKeyStatus":       {queryType: "DescribeKey", target: "status.kmsKey", field: "arn", want: keyARN},
		"DescribeKeyContext":      {queryType: "DescribeKey", target: "context.kmsKey", field: "arn", want: keyARN},
		"ListCertificatesStatus":  {queryType: "ListCertificates", target: "status.certificates", field: "certificateArn", want: certARN},
		"ListCertificatesContext": {queryType: "ListCertificates", target: "context.certificates", field: "certificateArn", want: certARN},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			filters := "" // DescribeKey takes none; ListCertificates requires one
			if tc.queryType == "ListCertificates" {
				filters = `"filters":[{"name":"domainName","values":["*.example.com"]}],`
			}
			rsp, err := f.RunFunction(context.Background(), &fnv1.RunFunctionRequest{
				Meta: &fnv1.RequestMeta{Tag: "test"},
				Input: resource.MustStructJSON(fmt.Sprintf(`{"apiVersion":"aws.fn.crossplane.io/v1beta1","kind":"Input",
					"queryType":%q,%s"parametersRef":"spec.kms","target":%q,"queryIntervalMinutes":10}`, tc.queryType, filters, tc.target)),
				Observed: &fnv1.State{Composite: &fnv1.Resource{Resource: resource.MustStructJSON(
					`{"apiVersion":"example.org/v1","kind":"XR","metadata":{"name":"test"},"spec":{"kms":{"keyId":"alias/platform/eks"}}}`)}},
			})
			if err != nil || hasFatal(rsp) {
				t.Fatalf("unexpected failure: %v %v", err, rsp.GetResults())
			}
			root, path, _ := strings.Cut(tc.target, ".")
			data := rsp.GetContext().AsMap()
			if root == "status" {
				data, _ = rsp.GetDesired().GetComposite().GetResource().AsMap()["status"].(map[string]any)
			}
			v, _ := GetNestedValue(data, path)
			first, last := v, v // a list's newest entry and its appended marker
			if l, ok := v.([]any); ok && len(l) > 0 {
				first, last = l[0], l[len(l)-1]
			}
			if got, _ := first.(map[string]any); got[tc.field] != tc.want {
				t.Errorf("%s = %v, want %s %s first", tc.target, v, tc.field, tc.want)
			}
			if stamped, _ := last.(map[string]any); root == "status" && stamped["lastQueryTime"] == nil {
				t.Errorf("%s = %v, want a lastQueryTime", tc.target, v)
			}
		})
	}
}

// --- dispatch + remaining skip paths ----------------------------------------

func TestAWSQueryUnsupportedType(t *testing.T) {
	creds := map[string][]byte{"credentials": []byte("[default]\naws_access_key_id = AK\naws_secret_access_key = SK\n")}
	if _, err := newQuery().awsQuery(context.Background(), creds, &v1beta1.Input{QueryType: "Nope"}); err == nil {
		t.Error("expected an error for an unsupported queryType")
	}
}

func TestRunFunctionSkipContextTarget(t *testing.T) {
	called := false
	f := &Function{log: logging.NewNopLogger(), awsQuery: &MockAWSQuery{fn: func(_ context.Context, _ map[string][]byte, _ *v1beta1.Input) (any, error) {
		called = true
		return nil, nil
	}}}
	ctx, err := structpb.NewStruct(map[string]any{"existing": "data"})
	if err != nil {
		t.Fatal(err)
	}
	req := &fnv1.RunFunctionRequest{
		Meta: &fnv1.RequestMeta{Tag: "test"},
		Input: resource.MustStructJSON(`{
			"apiVersion":"aws.fn.crossplane.io/v1beta1","kind":"Input",
			"queryType":"DescribeRegions","target":"context.existing","skipQueryWhenTargetHasData":true
		}`),
		Observed: &fnv1.State{Composite: &fnv1.Resource{Resource: resource.MustStructJSON(observedXR)}},
		Context:  ctx,
	}
	rsp, err := f.RunFunction(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if called {
		t.Error("awsQuery should not be called when the context target already has data")
	}
	if !hasCondition(rsp, "FunctionSkip") {
		t.Errorf("expected a FunctionSkip condition, got: %v", rsp.GetConditions())
	}
}

func TestToFilters(t *testing.T) {
	t.Run("OK", func(t *testing.T) {
		v := []any{
			map[string]any{"name": "tag:Env", "values": []any{"prod", "dev"}},
			map[string]any{"name": "state", "values": []any{"available"}},
		}
		got, err := toFilters(v)
		if err != nil {
			t.Fatal(err)
		}
		want := []v1beta1.Filter{
			{Name: "tag:Env", Values: []string{"prod", "dev"}},
			{Name: "state", Values: []string{"available"}},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("-want +got:\n%s", diff)
		}
	})
	t.Run("NotAList", func(t *testing.T) {
		if _, err := toFilters(map[string]any{}); err == nil {
			t.Error("expected error for non-list")
		}
	})
	t.Run("MissingName", func(t *testing.T) {
		if _, err := toFilters([]any{map[string]any{"values": []any{"x"}}}); err == nil {
			t.Error("expected error for missing name")
		}
	})
	t.Run("StringifiesValues", func(t *testing.T) {
		got, err := toFilters([]any{map[string]any{"name": "n", "values": []any{float64(1), true}}})
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Values[0] != "1" || got[0].Values[1] != "true" {
			t.Errorf("stringify failed: %v", got[0].Values)
		}
	})
}

func TestToParameters(t *testing.T) {
	t.Run("OK", func(t *testing.T) {
		got, err := toParameters(map[string]any{"serviceCode": "ec2", "n": float64(5)})
		if err != nil {
			t.Fatal(err)
		}
		if got["serviceCode"] != "ec2" || got["n"] != "5" {
			t.Errorf("got %v", got)
		}
	})
	t.Run("NotAMap", func(t *testing.T) {
		if _, err := toParameters([]any{}); err == nil {
			t.Error("expected error for non-map")
		}
	})
}

// TestRunFunctionResolvesRefs proves region/filters/parameters are resolved from
// the XR spec (overriding static values) before the query runs.
func TestRunFunctionResolvesRefs(t *testing.T) {
	var seen *v1beta1.Input
	f := &Function{log: logging.NewNopLogger(), awsQuery: &MockAWSQuery{fn: func(_ context.Context, _ map[string][]byte, in *v1beta1.Input) (any, error) {
		seen = in
		return []any{}, nil
	}}}
	req := &fnv1.RunFunctionRequest{
		Meta: &fnv1.RequestMeta{Tag: "test"},
		Input: resource.MustStructJSON(`{
			"apiVersion":"aws.fn.crossplane.io/v1beta1","kind":"Input",
			"queryType":"DescribeImages",
			"regionRef":"spec.region",
			"parameters":{"stale":"yes"},
			"parametersRef":"spec.imageParams",
			"filters":[{"name":"stale","values":["x"]}],
			"filtersRef":"spec.imageFilters",
			"target":"status.amis"
		}`),
		Observed: &fnv1.State{Composite: &fnv1.Resource{Resource: resource.MustStructJSON(`{
			"apiVersion":"example.io/v1alpha1","kind":"XAccount","metadata":{"name":"x"},
			"spec":{"region":"eu-central-1","imageParams":{"owners":"099720109477"},
			"imageFilters":[{"name":"name","values":["ubuntu-*"]}]}
		}`)}},
	}
	if _, err := f.RunFunction(context.Background(), req); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if seen == nil {
		t.Fatal("awsQuery was not called")
	}
	if seen.Region == nil || *seen.Region != "eu-central-1" {
		t.Errorf("regionRef not resolved: %v", seen.Region)
	}
	if seen.Parameters["owners"] != "099720109477" {
		t.Errorf("parametersRef not resolved: %v", seen.Parameters)
	}
	if _, stale := seen.Parameters["stale"]; stale {
		t.Error("parametersRef should override static parameters")
	}
	if len(seen.Filters) != 1 || seen.Filters[0].Name != "name" || len(seen.Filters[0].Values) != 1 || seen.Filters[0].Values[0] != "ubuntu-*" {
		t.Errorf("filtersRef not resolved/override failed: %v", seen.Filters)
	}
}

// TestRunFunctionResolvesAssumeRoleChainRef proves identity.assumeRoleChainRef
// replaces the static chain before the query runs (from context, spec or
// status), keeps it when the path is absent, and is fatal for a malformed value
// or for an absent path with no static chain to fall back to.
func TestRunFunctionResolvesAssumeRoleChainRef(t *testing.T) {
	const envRef = "context.[apiextensions.crossplane.io/environment].roleChain"
	static := []v1beta1.AssumeRole{{RoleARN: "arn:aws:iam::111111111111:role/static"}}
	runWith := func(t *testing.T, identity, ctx, xr string) (*fnv1.RunFunctionResponse, *v1beta1.Input) {
		t.Helper()
		var seen *v1beta1.Input
		f := &Function{log: logging.NewNopLogger(), awsQuery: &MockAWSQuery{fn: func(_ context.Context, _ map[string][]byte, in *v1beta1.Input) (any, error) {
			seen = in
			return map[string]any{}, nil
		}}}
		req := &fnv1.RunFunctionRequest{
			Meta: &fnv1.RequestMeta{Tag: "test"},
			Input: resource.MustStructJSON(fmt.Sprintf(`{
				"apiVersion":"aws.fn.crossplane.io/v1beta1","kind":"Input",
				"queryType":"GetCallerIdentity","target":"status.id",
				"identity":%s
			}`, identity)),
			Observed: &fnv1.State{Composite: &fnv1.Resource{Resource: resource.MustStructJSON(xr)}},
			Context:  resource.MustStructJSON(ctx),
		}
		rsp, err := f.RunFunction(context.Background(), req)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		return rsp, seen
	}
	run := func(t *testing.T, ref, ctx, xr string) (*fnv1.RunFunctionResponse, *v1beta1.Input) {
		t.Helper()
		return runWith(t, fmt.Sprintf(`{"assumeRoleChain":[{"roleARN":"arn:aws:iam::111111111111:role/static"}],"assumeRoleChainRef":%q}`, ref), ctx, xr)
	}

	chain := `[
		{"roleARN":"arn:aws:iam::222222222222:role/hop1","externalID":"ext-1","roleSessionName":"fn-aws-query",
		 "tags":{"team":"platform"},"transitiveTagKeys":["team"]},
		{"roleARN":"arn:aws:iam::333333333333:role/hop2"}]`
	want := []v1beta1.AssumeRole{
		{
			RoleARN:           "arn:aws:iam::222222222222:role/hop1",
			ExternalID:        aws.String("ext-1"),
			RoleSessionName:   aws.String("fn-aws-query"),
			Tags:              map[string]string{"team": "platform"},
			TransitiveTagKeys: []string{"team"},
		},
		{RoleARN: "arn:aws:iam::333333333333:role/hop2"},
	}
	sources := map[string]struct{ ref, ctx, xr string }{
		"ContextOverridesStatic": {ref: envRef, ctx: `{"apiextensions.crossplane.io/environment":{"roleChain":` + chain + `}}`, xr: observedXR},
		"SpecOverridesStatic":    {ref: "spec.roleChain", ctx: `{}`, xr: `{"apiVersion":"example.org/v1","kind":"XR","metadata":{"name":"test"},"spec":{"roleChain":` + chain + `}}`},
		"StatusOverridesStatic":  {ref: "status.roleChain", ctx: `{}`, xr: `{"apiVersion":"example.org/v1","kind":"XR","metadata":{"name":"test"},"status":{"roleChain":` + chain + `}}`},
	}
	for name, tc := range sources {
		t.Run(name, func(t *testing.T) {
			_, seen := run(t, tc.ref, tc.ctx, tc.xr)
			if seen == nil {
				t.Fatal("awsQuery was not called")
			}
			if diff := cmp.Diff(want, seen.Identity.AssumeRoleChain); diff != "" {
				t.Errorf("-want +got:\n%s", diff)
			}
		})
	}

	t.Run("AbsentKeepsStatic", func(t *testing.T) {
		_, seen := run(t, envRef, `{}`, observedXR)
		if seen == nil {
			t.Fatal("awsQuery was not called")
		}
		if diff := cmp.Diff(static, seen.Identity.AssumeRoleChain); diff != "" {
			t.Errorf("-want +got:\n%s", diff)
		}
	})

	// Without a static chain, an unresolved ref must not silently run the query
	// as the function's base identity.
	t.Run("AbsentWithoutStaticIsFatal", func(t *testing.T) {
		rsp, seen := runWith(t, fmt.Sprintf(`{"assumeRoleChainRef":%q}`, envRef), `{}`, observedXR)
		if seen != nil {
			t.Error("awsQuery should not be called when assumeRoleChainRef does not resolve and there is no static chain")
		}
		if !hasFatal(rsp) || !strings.Contains(rsp.GetResults()[0].GetMessage(), envRef) {
			t.Errorf("want a fatal result naming %q, got: %v", envRef, rsp.GetResults())
		}
	})

	cases := map[string]struct{ ref, chain, wantMsg string }{
		"UnrecognizedPrefix": {ref: "bogus.roleChain", chain: `[]`, wantMsg: "unrecognized reference"},
		"NotAList":           {ref: envRef, chain: `{"roleARN":"arn:aws:iam::222222222222:role/x"}`, wantMsg: "expected a list"},
		"NotAnObject":        {ref: envRef, chain: `["arn:aws:iam::222222222222:role/x"]`, wantMsg: "role 0 is not an object"},
		"MissingRoleARN":     {ref: envRef, chain: `[{"roleARN":"arn:aws:iam::222222222222:role/x"},{"externalID":"e"}]`, wantMsg: "role 1 is missing"},
		"WrongFieldType":     {ref: envRef, chain: `[{"roleARN":"arn:aws:iam::222222222222:role/x","tags":"team"}]`, wantMsg: "role 0"},
		"UnknownField":       {ref: envRef, chain: `[{"roleARN":"arn:aws:iam::222222222222:role/x","externalId":"e"}]`, wantMsg: "role 0"},
		"EmptyList":          {ref: envRef, chain: `[]`, wantMsg: "empty list"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rsp, seen := run(t, tc.ref, fmt.Sprintf(`{"apiextensions.crossplane.io/environment":{"roleChain":%s}}`, tc.chain), observedXR)
			if seen != nil {
				t.Error("awsQuery should not be called for a malformed assumeRoleChainRef")
			}
			msg := rsp.GetResults()[0].GetMessage()
			if !hasFatal(rsp) || !strings.Contains(msg, tc.ref) || !strings.Contains(msg, tc.wantMsg) {
				t.Errorf("want a fatal result naming %q and %q, got: %v", tc.ref, tc.wantMsg, rsp.GetResults())
			}
		})
	}
}

func TestRunFunctionIntervalSkip(t *testing.T) {
	called := false
	f := &Function{log: logging.NewNopLogger(), awsQuery: &MockAWSQuery{fn: func(_ context.Context, _ map[string][]byte, _ *v1beta1.Input) (any, error) {
		called = true
		return nil, nil
	}}}
	// A recent lastQueryTime within the interval must cause a skip.
	now := time.Now().Format(time.RFC3339)
	observed := fmt.Sprintf(`{"apiVersion":"example.org/v1","kind":"XR","metadata":{"name":"test"},"status":{"data":[{"lastQueryTime":%q}]}}`, now)
	req := &fnv1.RunFunctionRequest{
		Meta: &fnv1.RequestMeta{Tag: "test"},
		Input: resource.MustStructJSON(`{
			"apiVersion":"aws.fn.crossplane.io/v1beta1","kind":"Input",
			"queryType":"DescribeRegions","target":"status.data","queryIntervalMinutes":60
		}`),
		Observed: &fnv1.State{Composite: &fnv1.Resource{Resource: resource.MustStructJSON(observed)}},
	}
	rsp, err := f.RunFunction(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if called {
		t.Error("awsQuery should not be called within the query interval")
	}
	if !hasCondition(rsp, "FunctionSkip") {
		t.Errorf("expected a FunctionSkip condition, got: %v", rsp.GetConditions())
	}
}
