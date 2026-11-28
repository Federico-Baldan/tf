package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// planWithProviders builds a plan holding only `configuration.provider_config`,
// in the shape terraform 1.12 and 1.17 write it.
func planWithProviders(t *testing.T, providerConfig string) *Plan {
	t.Helper()
	p, err := parsePlan([]byte(`{"configuration":{"provider_config":` + providerConfig + `}}`))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

const awsProvider = `{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws"}}`

const awsConfig = `[default]
region = us-west-2

[profile prod]
sso_session = corp
sso_account_id = 123456789012
sso_role_name = AdministratorAccess
region = eu-west-1

[profile dev]
role_arn = arn:aws:iam::210987654321:role/Deployer
source_profile = prod
region = eu-south-1

[sso-session corp]
sso_region = eu-west-1
sso_start_url = https://corp.awsapps.com/start
`

func TestCloudContextAWS(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		env      map[string]string
		want     []string
	}{
		{"sso profile from AWS_PROFILE (asp prod)", awsProvider,
			map[string]string{"AWS_PROFILE": "prod"},
			[]string{"AWS prod · 123456789012 · AdministratorAccess · eu-west-1"}},
		{"AWS_DEFAULT_PROFILE when AWS_PROFILE is unset", awsProvider,
			map[string]string{"AWS_DEFAULT_PROFILE": "prod"},
			[]string{"AWS prod · 123456789012 · AdministratorAccess · eu-west-1"}},
		{"AWS_REGION beats the profile region", awsProvider,
			map[string]string{"AWS_PROFILE": "prod", "AWS_REGION": "us-east-1", "AWS_DEFAULT_REGION": "ap-south-1"},
			[]string{"AWS prod · 123456789012 · AdministratorAccess · us-east-1"}},
		{"AWS_DEFAULT_REGION when AWS_REGION is unset", awsProvider,
			map[string]string{"AWS_PROFILE": "prod", "AWS_DEFAULT_REGION": "ap-south-1"},
			[]string{"AWS prod · 123456789012 · AdministratorAccess · ap-south-1"}},
		{"role profile: account and role from role_arn", awsProvider,
			map[string]string{"AWS_PROFILE": "dev"},
			[]string{"AWS dev · 210987654321 · Deployer · eu-south-1"}},
		{"no profile anywhere: the default profile", awsProvider, nil,
			[]string{"AWS default · us-west-2"}},
		{"profile literal in the provider block beats AWS_PROFILE",
			`{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"profile":{"constant_value":"dev"},"region":{"constant_value":"eu-central-1"}}}}`,
			map[string]string{"AWS_PROFILE": "prod", "AWS_REGION": "us-east-1"},
			[]string{"AWS dev · 210987654321 · Deployer · eu-central-1"}},
		{"profile from a variable is reported, not guessed",
			`{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"profile":{"references":["var.aws_profile"]}}}}`,
			map[string]string{"AWS_PROFILE": "prod", "AWS_REGION": "us-east-1"},
			[]string{"AWS profile from var.aws_profile · us-east-1"}},
		{"static keys in the environment win over the profile", awsProvider,
			map[string]string{"AWS_PROFILE": "prod", "AWS_ACCESS_KEY_ID": "AKIAEXAMPLE", "AWS_SECRET_ACCESS_KEY": "x", "AWS_REGION": "us-east-1"},
			[]string{"AWS keys from AWS_ACCESS_KEY_ID · us-east-1"}},
		// the SDK takes keys from the environment only as a pair (Credentials.HasKeys)
		{"an access key id without its secret is not used", awsProvider,
			map[string]string{"AWS_PROFILE": "prod", "AWS_ACCESS_KEY_ID": "AKIAEXAMPLE"},
			[]string{"AWS prod · 123456789012 · AdministratorAccess · eu-west-1"}},
		{"aws-vault: the keys belong to the AWS_VAULT profile", awsProvider,
			map[string]string{"AWS_VAULT": "prod", "AWS_ACCESS_KEY_ID": "ASIAEXAMPLE", "AWS_SECRET_ACCESS_KEY": "x"},
			[]string{"AWS prod (aws-vault) · 123456789012 · AdministratorAccess · eu-west-1"}},
		{"assume_role in the provider block sets the account",
			`{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"assume_role":[{"role_arn":{"constant_value":"arn:aws:iam::111122223333:role/Ops"}}]}}}`,
			map[string]string{"AWS_PROFILE": "prod"},
			[]string{"AWS prod · 111122223333 · Ops · eu-west-1"}},
		// aws-sdk-go-base assumes the block's role with whatever keys it found:
		// the role's account is where changes land
		{"assume_role applies over keys from the environment",
			`{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"assume_role":[{"role_arn":{"constant_value":"arn:aws:iam::111122223333:role/Ops"}}]}}}`,
			map[string]string{"AWS_ACCESS_KEY_ID": "AKIAEXAMPLE", "AWS_SECRET_ACCESS_KEY": "x", "AWS_REGION": "us-east-1"},
			[]string{"AWS keys from AWS_ACCESS_KEY_ID · 111122223333 · Ops · us-east-1"}},
		{"assume_role applies over keys in the provider block",
			`{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"access_key":{"constant_value":"AKIAEXAMPLE"},"secret_key":{"constant_value":"x"},` +
				`"assume_role":[{"role_arn":{"constant_value":"arn:aws:iam::111122223333:role/Ops"}}]}}}`,
			map[string]string{"AWS_REGION": "us-east-1"},
			[]string{"AWS keys in the provider block · 111122223333 · Ops · us-east-1"}},
		{"assume_role applies over a profile set by a variable",
			`{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"profile":{"references":["var.p"]},` +
				`"assume_role":[{"role_arn":{"constant_value":"arn:aws:iam::111122223333:role/Ops"}}]}}}`,
			map[string]string{"AWS_REGION": "us-east-1"},
			[]string{"AWS profile from var.p · 111122223333 · Ops · us-east-1"}},
		// terraform writes an expression with no references and no constant
		// value (a function call) as {}: set, but unknown until apply
		{"profile from a function call is reported, not taken from AWS_PROFILE",
			`{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"profile":{}}}}`,
			map[string]string{"AWS_PROFILE": "prod", "AWS_REGION": "us-east-1"},
			[]string{"AWS profile from an expression · us-east-1"}},
		{"role_arn from a function call does not show the profile's account",
			`{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"assume_role":[{"role_arn":{}}]}}}`,
			map[string]string{"AWS_PROFILE": "prod"},
			[]string{"AWS prod · role from an expression · eu-west-1"}},
		{"profile = null is no profile",
			`{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"profile":{"constant_value":null}}}}`,
			map[string]string{"AWS_PROFILE": "prod"},
			[]string{"AWS prod · 123456789012 · AdministratorAccess · eu-west-1"}},
		// a newline in a value must not split the target over two screen lines
		{"newline in the environment stays on one line", awsProvider,
			map[string]string{"AWS_PROFILE": "ghost\nINJECTED", "AWS_REGION": "us-east-1"},
			[]string{"AWS ghost�INJECTED · us-east-1"}},
		{"alias and module are named",
			`{"aws.us":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","alias":"us","expressions":{"region":{"constant_value":"us-east-1"}}},` +
				`"module.net:aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","module_address":"module.net"}}`,
			map[string]string{"AWS_PROFILE": "prod"},
			[]string{"AWS prod · 123456789012 · AdministratorAccess · us-east-1 (alias us)",
				"AWS prod · 123456789012 · AdministratorAccess · eu-west-1 (module.net)"}},
		{"identical providers are listed once",
			`{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws"},"module.a:aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","module_address":"module.a"},` +
				`"module.b:aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","module_address":"module.b"}}`,
			map[string]string{"AWS_PROFILE": "prod"},
			[]string{"AWS prod · 123456789012 · AdministratorAccess · eu-west-1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			writeFile(t, filepath.Join(home, ".aws", "config"), awsConfig)
			got := cloudContext(planWithProviders(t, tc.provider), envOf(tc.env), home)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestCloudContextAWSConfigFileLocation(t *testing.T) {
	home := t.TempDir()
	custom := filepath.Join(home, "elsewhere", "aws.conf")
	writeFile(t, custom, "[profile ops]\nsso_account_id = 444455556666\nsso_role_name = ReadOnly\nregion = sa-east-1\n")
	got := cloudContext(planWithProviders(t, awsProvider), envOf(map[string]string{"AWS_PROFILE": "ops", "AWS_CONFIG_FILE": custom}), home)
	if want := []string{"AWS ops · 444455556666 · ReadOnly · sa-east-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("AWS_CONFIG_FILE: got %q, want %q", got, want)
	}
	// shared_config_files in the provider block wins, with ~ expanded
	writeFile(t, filepath.Join(home, "block.conf"), "[profile ops]\nsso_account_id = 777788889999\nsso_role_name = Admin\n")
	p := planWithProviders(t, `{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"shared_config_files":{"constant_value":["~/block.conf"]}}}}`)
	got = cloudContext(p, envOf(map[string]string{"AWS_PROFILE": "ops", "AWS_CONFIG_FILE": custom}), home)
	if want := []string{"AWS ops · 777788889999 · Admin"}; !reflect.DeepEqual(got, want) {
		t.Errorf("shared_config_files: got %q, want %q", got, want)
	}
	// shared_config_files from a function call (pathexpand...) can't be read,
	// and AWS_CONFIG_FILE is not what the provider uses then
	p = planWithProviders(t, `{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"shared_config_files":{}}}}`)
	got = cloudContext(p, envOf(map[string]string{"AWS_PROFILE": "ops", "AWS_CONFIG_FILE": custom}), home)
	if want := []string{"AWS ops"}; !reflect.DeepEqual(got, want) {
		t.Errorf("computed shared_config_files: got %q, want %q", got, want)
	}
}

// a profile missing from the config, or no config file at all, still names
// the profile terraform will use
func TestCloudContextAWSNoConfigFile(t *testing.T) {
	got := cloudContext(planWithProviders(t, awsProvider), envOf(map[string]string{"AWS_PROFILE": "ghost"}), t.TempDir())
	if want := []string{"AWS ghost"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The SDK merges the config files first, then [profile default] replaces
// [default] whole (aws-sdk-go-v2 config/shared_config.go, loadIniFiles then
// processConfigSections/renameProfileSection): a key only [default] has is
// dropped, it is not merged in.
func TestCloudContextAWSProfileDefaultReplacesDefault(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".aws", "config"),
		"[default]\nregion = eu-west-1\nsso_account_id = 111111111111\n\n[profile default]\nsso_account_id = 222222222222\nsso_role_name = Admin\n")
	got := cloudContext(planWithProviders(t, awsProvider), envOf(nil), home)
	if want := []string{"AWS default · 222222222222 · Admin"}; !reflect.DeepEqual(got, want) {
		t.Errorf("one file: got %q, want %q", got, want)
	}
	// across files too: a later file's [default] doesn't beat an earlier [profile default]
	writeFile(t, filepath.Join(home, "a.conf"), "[profile default]\nregion = eu-south-1\n")
	writeFile(t, filepath.Join(home, "b.conf"), "[default]\nregion = us-east-1\nsso_account_id = 111111111111\n")
	p := planWithProviders(t, `{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"shared_config_files":{"constant_value":["~/a.conf","~/b.conf"]}}}}`)
	got = cloudContext(p, envOf(nil), home)
	if want := []string{"AWS default · eu-south-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("two files: got %q, want %q", got, want)
	}
	// [default] alone, split over two files, is still merged key by key
	writeFile(t, filepath.Join(home, "c.conf"), "[default]\nsso_account_id = 333333333333\n")
	p = planWithProviders(t, `{"aws":{"name":"aws","full_name":"registry.terraform.io/hashicorp/aws","expressions":{"shared_config_files":{"constant_value":["~/b.conf","~/c.conf"]}}}}`)
	got = cloudContext(p, envOf(nil), home)
	if want := []string{"AWS default · 333333333333 · us-east-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("[default] over two files: got %q, want %q", got, want)
	}
}

const azureProvider = `{"azurerm":{"name":"azurerm","full_name":"registry.terraform.io/hashicorp/azurerm"}}`

// azureProfile.json as the Azure CLI writes it: UTF-8 with a byte order mark
const azureProfile = "\ufeff" + `{"installationId":"x","subscriptions":[` +
	`{"id":"11111111-1111-1111-1111-111111111111","name":"Contoso Dev","isDefault":false,"tenantId":"t","user":{"name":"me@contoso.com","type":"user"}},` +
	`{"id":"22222222-2222-2222-2222-222222222222","name":"Contoso Prod","isDefault":true,"tenantId":"t","user":{"name":"me@contoso.com","type":"user"}}]}`

func TestCloudContextAzure(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		env      map[string]string
		profile  bool
		want     []string
	}{
		{"az CLI default subscription", azureProvider, nil, true,
			[]string{"Azure Contoso Prod (22222222-2222-2222-2222-222222222222)"}},
		{"ARM_SUBSCRIPTION_ID beats the az default", azureProvider,
			map[string]string{"ARM_SUBSCRIPTION_ID": "11111111-1111-1111-1111-111111111111"}, true,
			[]string{"Azure Contoso Dev (11111111-1111-1111-1111-111111111111)"}},
		{"subscription_id literal beats ARM_SUBSCRIPTION_ID",
			`{"azurerm":{"name":"azurerm","full_name":"registry.terraform.io/hashicorp/azurerm","expressions":{"subscription_id":{"constant_value":"22222222-2222-2222-2222-222222222222"}}}}`,
			map[string]string{"ARM_SUBSCRIPTION_ID": "11111111-1111-1111-1111-111111111111"}, true,
			[]string{"Azure Contoso Prod (22222222-2222-2222-2222-222222222222)"}},
		{"unknown id is still shown", azureProvider,
			map[string]string{"ARM_SUBSCRIPTION_ID": "33333333-3333-3333-3333-333333333333"}, true,
			[]string{"Azure 33333333-3333-3333-3333-333333333333"}},
		{"subscription from a variable",
			`{"azurerm":{"name":"azurerm","full_name":"registry.terraform.io/hashicorp/azurerm","expressions":{"subscription_id":{"references":["var.sub"]}}}}`,
			nil, true, []string{"Azure subscription from var.sub"}},
		{"nothing set and no az login", azureProvider, nil, false,
			[]string{"Azure subscription not set"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.profile {
				writeFile(t, filepath.Join(home, ".azure", "azureProfile.json"), azureProfile)
			}
			got := cloudContext(planWithProviders(t, tc.provider), envOf(tc.env), home)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestCloudContextAzureConfigDir(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "azcfg")
	writeFile(t, filepath.Join(dir, "azureProfile.json"), azureProfile)
	got := cloudContext(planWithProviders(t, azureProvider), envOf(map[string]string{"AZURE_CONFIG_DIR": dir}), home)
	if want := []string{"Azure Contoso Prod (22222222-2222-2222-2222-222222222222)"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestCloudContextGCP(t *testing.T) {
	google := `{"google":{"name":"google","full_name":"registry.terraform.io/hashicorp/google"}}`
	cases := []struct {
		name     string
		provider string
		env      map[string]string
		want     []string
	}{
		{"project and region from the environment, in precedence order", google,
			map[string]string{"GOOGLE_CLOUD_PROJECT": "second", "GCLOUD_PROJECT": "third", "CLOUDSDK_CORE_PROJECT": "fourth",
				"GCLOUD_REGION": "europe-west1", "CLOUDSDK_COMPUTE_REGION": "us-central1"},
			[]string{"GCP second · europe-west1"}},
		{"GOOGLE_PROJECT first", google,
			map[string]string{"GOOGLE_PROJECT": "first", "GOOGLE_CLOUD_PROJECT": "second", "GOOGLE_REGION": "europe-west8"},
			[]string{"GCP first · europe-west8"}},
		{"literals in the provider block win",
			`{"google":{"name":"google","full_name":"registry.terraform.io/hashicorp/google","expressions":{"project":{"constant_value":"blockproj"},"region":{"constant_value":"asia-east1"}}}}`,
			map[string]string{"GOOGLE_PROJECT": "envproj", "GOOGLE_REGION": "europe-west8"},
			[]string{"GCP blockproj · asia-east1"}},
		{"google-beta and impersonation",
			`{"google-beta":{"name":"google-beta","full_name":"registry.terraform.io/hashicorp/google-beta"}}`,
			map[string]string{"GOOGLE_PROJECT": "p", "GOOGLE_IMPERSONATE_SERVICE_ACCOUNT": "tf@p.iam.gserviceaccount.com"},
			[]string{"GCP p · as tf@p.iam.gserviceaccount.com"}},
		{"no project: resources must name their own", google, nil,
			[]string{"GCP project not set"}},
		{"project from a function call is reported, not taken from GOOGLE_PROJECT",
			`{"google":{"name":"google","full_name":"registry.terraform.io/hashicorp/google","expressions":{"project":{}}}}`,
			map[string]string{"GOOGLE_PROJECT": "envproj", "GOOGLE_REGION": "europe-west8"},
			[]string{"GCP project from an expression · europe-west8"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			// gcloud's own project is not used by the provider, so it must not show
			writeFile(t, filepath.Join(home, ".config", "gcloud", "configurations", "config_default"), "[core]\nproject = gcloudproj\n")
			got := cloudContext(planWithProviders(t, tc.provider), envOf(tc.env), home)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

const ociProvider = `{"oci":{"name":"oci","full_name":"registry.terraform.io/oracle/oci"}}`

const ociConfig = `[DEFAULT]
user=ocid1.user.oc1..aaaauser
fingerprint=aa:bb
key_file=~/.oci/key.pem
tenancy=ocid1.tenancy.oc1..aaaaaaaadefaultt
region=eu-frankfurt-1

[PROD]
tenancy=ocid1.tenancy.oc1..aaaaaaaaprodtena
region=us-ashburn-1

[PHOENIX]
region=us-phoenix-1
`

func TestCloudContextOCI(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		env      map[string]string
		want     []string
	}{
		{"DEFAULT profile when none is set", ociProvider, nil,
			[]string{"OCI DEFAULT · eu-frankfurt-1 · tenancy …defaultt"}},
		{"OCI_CONFIG_FILE_PROFILE", ociProvider,
			map[string]string{"OCI_CONFIG_FILE_PROFILE": "PROD"},
			[]string{"OCI PROD · us-ashburn-1 · tenancy …prodtena"}},
		{"TF_VAR_config_file_profile beats OCI_CONFIG_FILE_PROFILE", ociProvider,
			map[string]string{"TF_VAR_config_file_profile": "DEFAULT", "OCI_CONFIG_FILE_PROFILE": "PROD"},
			[]string{"OCI DEFAULT · eu-frankfurt-1 · tenancy …defaultt"}},
		{"region and tenancy from the environment beat the file", ociProvider,
			map[string]string{"OCI_CONFIG_FILE_PROFILE": "PROD", "OCI_REGION": "uk-london-1", "OCI_TENANCY_OCID": "ocid1.tenancy.oc1..aaaaaaaaenvtenan"},
			[]string{"OCI PROD · uk-london-1 · tenancy …envtenan"}},
		// the SDK's CustomProfileConfigProvider falls back to [DEFAULT]
		{"a named profile takes what it leaves out from DEFAULT", ociProvider,
			map[string]string{"OCI_CONFIG_FILE_PROFILE": "PHOENIX"},
			[]string{"OCI PHOENIX · us-phoenix-1 · tenancy …defaultt"}},
		{"literals in the provider block win",
			`{"oci":{"name":"oci","full_name":"registry.terraform.io/oracle/oci","expressions":{"config_file_profile":{"constant_value":"PROD"},"region":{"constant_value":"ap-tokyo-1"}}}}`,
			map[string]string{"OCI_CONFIG_FILE_PROFILE": "DEFAULT", "OCI_REGION": "uk-london-1"},
			[]string{"OCI PROD · ap-tokyo-1 · tenancy …prodtena"}},
		{"instance principal needs no profile",
			`{"oci":{"name":"oci","full_name":"registry.terraform.io/oracle/oci","expressions":{"auth":{"constant_value":"InstancePrincipal"},"region":{"constant_value":"us-phoenix-1"}}}}`,
			nil, []string{"OCI InstancePrincipal · us-phoenix-1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			writeFile(t, filepath.Join(home, ".oci", "config"), ociConfig)
			got := cloudContext(planWithProviders(t, tc.provider), envOf(tc.env), home)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// OCI_CONFIG_FILE is the fallback when ~/.oci/config is missing and no
// profile was named, as in the OCI Go SDK
func TestCloudContextOCIConfigFileFallback(t *testing.T) {
	home := t.TempDir()
	alt := filepath.Join(home, "alt", "oci.conf")
	writeFile(t, alt, "[DEFAULT]\ntenancy=ocid1.tenancy.oc1..aaaaaaaaalternat\nregion=sa-saopaulo-1\n")
	got := cloudContext(planWithProviders(t, ociProvider), envOf(map[string]string{"OCI_CONFIG_FILE": alt}), home)
	if want := []string{"OCI DEFAULT · sa-saopaulo-1 · tenancy …alternat"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// only cloud providers are described; the builtin terraform provider, tls,
// random... say nothing about where changes land
func TestCloudContextIgnoresOtherProviders(t *testing.T) {
	p := planWithProviders(t, `{"terraform":{"name":"terraform","full_name":"terraform.io/builtin/terraform"},"tls":{"name":"tls","full_name":"registry.terraform.io/hashicorp/tls"}}`)
	if got := cloudContext(p, envOf(nil), t.TempDir()); len(got) != 0 {
		t.Errorf("got %q", got)
	}
	if got := cloudContext(&Plan{}, envOf(nil), t.TempDir()); len(got) != 0 {
		t.Errorf("plan without configuration: got %q", got)
	}
}

// the review header names the target above the tree
func TestReviewShowsTarget(t *testing.T) {
	m := model{stage: stageReview, width: 100, height: 20, cfg: config{sub: "apply"},
		plan: &Plan{}, cloud: []string{"AWS prod · 123456789012 · AdministratorAccess · eu-west-1"}}
	out := m.viewReview()
	if !strings.Contains(out, "target") || !strings.Contains(out, "AWS prod · 123456789012") {
		t.Errorf("target line missing:\n%s", out)
	}
	if lines := strings.Count(out, "\n") + 1; lines > m.height {
		t.Errorf("view is %d lines, taller than the %d-line terminal", lines, m.height)
	}
}

// several clouds get a line each: one long line cut at the screen edge hid
// the last ones (seen with AWS, Azure, GCP and OCI at 140 columns)
func TestReviewShowsEveryTarget(t *testing.T) {
	targets := []string{
		"AWS prod · 123456789012 · AdministratorAccess · eu-west-1",
		"Azure Contoso Prod (22222222-2222-2222-2222-222222222222)",
		"GCP my-gcp-project · europe-west8",
		"OCI DEFAULT · eu-frankfurt-1 · tenancy …faketena",
	}
	m := model{stage: stageReview, width: 80, height: 20, cfg: config{sub: "apply"}, plan: &Plan{}, cloud: targets}
	out := m.viewReview()
	for _, want := range []string{"AWS prod", "Azure Contoso Prod", "GCP my-gcp-project", "OCI DEFAULT"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q not shown:\n%s", want, out)
		}
	}
	if lines := strings.Count(out, "\n") + 1; lines > m.height {
		t.Errorf("view is %d lines, taller than the %d-line terminal", lines, m.height)
	}
	// past four, the rest are counted, not dropped silently
	m.cloud = append(targets, "AWS dev · 210987654321 · Deployer · eu-south-1 (alias dev)", "GCP other")
	out = m.viewReview()
	if !strings.Contains(out, "+3 more") {
		t.Errorf("hidden targets not counted:\n%s", out)
	}
	if lines := strings.Count(out, "\n") + 1; lines > m.height {
		t.Errorf("view is %d lines, taller than the %d-line terminal", lines, m.height)
	}
}
