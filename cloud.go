package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// cloudContext says where a plan's changes will land: one line per cloud
// provider block (AWS, Azure, GCP, OCI) naming the profile, account,
// subscription or project and region that provider will use.
//
// It follows each provider's documented precedence: a literal argument in
// the provider block, then the environment, then the CLI's own config file
// (~/.aws/config, azureProfile.json, ~/.oci/config). It never uses or shows
// a credential those files may hold and makes no network call. A block argument set by an
// expression is named ("from var.env"), not guessed: the plan records only
// the references, so `var.env` and "${var.env}-admin" look the same.
func cloudContext(p *Plan, getenv func(string) string, home string) []string {
	if p == nil || p.Configuration == nil {
		return nil
	}
	pcs := p.Configuration.ProviderConfig
	var out []string
	seen := map[string]bool{}
	// sorted keys put the root block ("aws") before aliases and modules
	for _, key := range slices.Sorted(maps.Keys(pcs)) {
		pc := pcs[key]
		var line string
		switch providerType(pc.FullName) {
		case "aws":
			line = awsTarget(pc.Expressions, getenv, home)
		case "azurerm":
			line = azureTarget(pc.Expressions, getenv, home)
		case "google", "google-beta":
			line = gcpTarget(pc.Expressions, getenv)
		case "oci":
			line = ociTarget(pc.Expressions, getenv, home)
		default:
			continue
		}
		line = oneLine(line) // values come from env and files: no escape sequences or line breaks
		if seen[line] {
			continue // the same target again, e.g. a module inheriting the root provider
		}
		seen[line] = true
		var where []string
		if pc.ModuleAddress != "" {
			where = append(where, pc.ModuleAddress)
		}
		if pc.Alias != "" {
			where = append(where, "alias "+pc.Alias)
		}
		if len(where) > 0 {
			line += " (" + strings.Join(where, ", ") + ")"
		}
		out = append(out, line)
	}
	return out
}

// providerType is the last part of a provider source address:
// "registry.terraform.io/hashicorp/aws" → "aws".
func providerType(fullName string) string {
	return fullName[strings.LastIndex(fullName, "/")+1:]
}

// providerArg is one provider block argument as the plan records it: a
// literal value, or the first reference of the expression computing it.
type providerArg struct {
	val  any    // literal (constant_value); nil when unset or computed
	from string // when computed: "var.env", or "an expression" if it refers to nothing
}

func (a providerArg) set() bool { return a.val != nil || a.from != "" }

func (a providerArg) str() string {
	s, _ := a.val.(string)
	return s
}

// argAt finds an argument, stepping into nested blocks (lists of argument
// maps) along path; of repeated blocks the last counts, as in an assume_role
// chain.
func argAt(exprs map[string]any, path ...string) providerArg {
	var cur any = exprs
	for _, step := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return providerArg{}
		}
		cur = m[step]
		if blocks, ok := cur.([]any); ok {
			if len(blocks) == 0 {
				return providerArg{}
			}
			cur = blocks[len(blocks)-1]
		}
	}
	e, ok := cur.(map[string]any)
	if !ok {
		return providerArg{} // not in the block
	}
	if v, ok := e["constant_value"]; ok {
		return providerArg{val: v} // nil for `= null`, which leaves it unset
	}
	if refs, _ := e["references"].([]any); len(refs) > 0 {
		s, _ := refs[0].(string)
		return providerArg{from: s}
	}
	// set, but by an expression that refers to nothing, such as a function
	// call: terraform writes it as {}
	return providerArg{from: "an expression"}
}

// setting resolves one value: a literal in the block, else the first of
// envs that is set. A computed block value reads "<what> from <reference>".
func setting(a providerArg, what string, getenv func(string) string, envs ...string) string {
	if a.from != "" {
		return what + " from " + a.from
	}
	if s := a.str(); s != "" {
		return s
	}
	for _, e := range envs {
		if v := getenv(e); v != "" {
			return v
		}
	}
	return ""
}

// joinDot joins the non-empty parts with " · ".
func joinDot(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " · ")
}

func expandHome(path, home string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return filepath.Join(home, rest)
	}
	return path
}

// iniSections parses an INI-style file, the format of ~/.aws/config and
// ~/.oci/config, into section → key → value. Section names have their
// inner spacing normalised ("profile   x" → "profile x").
func iniSections(data []byte) map[string]map[string]string {
	out := map[string]map[string]string{}
	var cur map[string]string
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || line[0] == '#' || line[0] == ';':
		case line[0] == '[' && strings.HasSuffix(line, "]"):
			name := strings.Join(strings.Fields(line[1:len(line)-1]), " ")
			if out[name] == nil {
				out[name] = map[string]string{}
			}
			cur = out[name]
		case cur != nil:
			if k, v, ok := strings.Cut(line, "="); ok {
				cur[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	return out
}

// ---- AWS: terraform-provider-aws, aws-sdk-go-base and the AWS SDK for Go v2 ----

// awsTarget names the profile, account, role and region. Precedence, from
// the provider docs and SDK source: keys or a profile in the block; then
// AWS_ACCESS_KEY_ID (which beats AWS_PROFILE, that being only an
// environment default); then AWS_PROFILE, AWS_DEFAULT_PROFILE, "default".
// The account comes from the profile (sso_account_id, or role_arn when it
// assumes a role) unless the block assumes a role itself, which it does
// with whatever credentials were found, keys included.
func awsTarget(x map[string]any, getenv func(string) string, home string) string {
	region := setting(argAt(x, "region"), "region", getenv, "AWS_REGION", "AWS_DEFAULT_REGION")
	// a role in the block is assumed with whatever credentials were found
	var blockAccount, blockRole string
	ra := argAt(x, "assume_role", "role_arn")
	if ra.from != "" {
		blockRole = "role from " + ra.from
	} else if arn := ra.str(); arn != "" {
		blockAccount, blockRole = arnAccountRole(arn)
	}
	pa := argAt(x, "profile")
	if pa.from != "" {
		return joinDot("AWS profile from "+pa.from, blockAccount, blockRole, region)
	}
	profile := pa.str()
	if profile == "" {
		profile = cmp.Or(getenv("AWS_PROFILE"), getenv("AWS_DEFAULT_PROFILE"))
	}
	creds, tag := "", ""
	switch {
	case argAt(x, "access_key").set():
		creds = "AWS keys in the provider block"
	// the SDK uses keys from the environment only as a pair
	case pa.str() == "" && getenv("AWS_ACCESS_KEY_ID") != "" && getenv("AWS_SECRET_ACCESS_KEY") != "":
		if v := getenv("AWS_VAULT"); v != "" {
			profile, tag = v, " (aws-vault)" // aws-vault exports that profile's keys
		} else {
			creds = "AWS keys from AWS_ACCESS_KEY_ID"
		}
	}
	if profile == "" {
		profile = "default"
	}
	sec := awsProfile(awsConfigFiles(x, getenv, home), profile)
	if region == "" {
		region = sec["region"]
	}
	var account, role string
	if creds == "" { // the profile supplies the credentials
		account, role = sec["sso_account_id"], sec["sso_role_name"]
		if arn := sec["role_arn"]; arn != "" {
			account, role = arnAccountRole(arn)
		}
	}
	if blockRole != "" {
		account, role = blockAccount, blockRole
	}
	if creds == "" {
		creds = "AWS " + profile + tag
	}
	return joinDot(creds, account, role, region)
}

// awsConfigFiles: shared_config_files in the block, else AWS_CONFIG_FILE,
// else ~/.aws/config. A computed list can't be read.
func awsConfigFiles(x map[string]any, getenv func(string) string, home string) []string {
	if a := argAt(x, "shared_config_files"); a.set() {
		var files []string
		list, _ := a.val.([]any)
		for _, f := range list {
			if s, ok := f.(string); ok {
				files = append(files, expandHome(s, home))
			}
		}
		return files
	}
	if f := getenv("AWS_CONFIG_FILE"); f != "" {
		return []string{expandHome(f, home)}
	}
	return []string{filepath.Join(home, ".aws", "config")}
}

// awsProfile merges a profile's settings across the config files, later
// files winning. The default profile is [default] or [profile default]; as
// in the SDK (loadIniFiles, then renameProfileSection) the files are merged
// first and then [profile default], when there is one, replaces [default]
// whole instead of being merged into it. Any other profile is [profile name].
func awsProfile(files []string, name string) map[string]string {
	merged := map[string]map[string]string{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for n, kv := range iniSections(data) {
			if merged[n] == nil {
				merged[n] = map[string]string{}
			}
			maps.Copy(merged[n], kv)
		}
	}
	if out, ok := merged["profile "+name]; ok {
		return out
	}
	if name == "default" && merged["default"] != nil {
		return merged["default"]
	}
	return map[string]string{}
}

// arnAccountRole splits arn:aws:iam::123456789012:role/path/Name into the
// account and the role name.
func arnAccountRole(arn string) (account, role string) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return "", ""
	}
	return parts[4], parts[5][strings.LastIndex(parts[5], "/")+1:]
}

// ---- Azure: terraform-provider-azurerm and the Azure CLI ----

// azureTarget names the subscription: subscription_id in the block, else
// ARM_SUBSCRIPTION_ID, else the Azure CLI's default subscription, as the
// provider docs list. Names come from the CLI's azureProfile.json.
func azureTarget(x map[string]any, getenv func(string) string, home string) string {
	sub := setting(argAt(x, "subscription_id"), "subscription", getenv, "ARM_SUBSCRIPTION_ID")
	if strings.HasPrefix(sub, "subscription from ") {
		return "Azure " + sub
	}
	subs := azureSubscriptions(getenv, home)
	if sub == "" {
		for _, s := range subs {
			if s.IsDefault {
				sub = s.ID
			}
		}
	}
	if sub == "" {
		return "Azure subscription not set"
	}
	for _, s := range subs {
		if strings.EqualFold(s.ID, sub) && s.Name != "" {
			return "Azure " + s.Name + " (" + s.ID + ")"
		}
	}
	return "Azure " + sub
}

type azureSub struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsDefault bool   `json:"isDefault"`
}

// azureSubscriptions reads the subscription list `az login` keeps in
// azureProfile.json ($AZURE_CONFIG_DIR, default ~/.azure). The CLI writes it
// with a byte order mark. It holds no tokens.
func azureSubscriptions(getenv func(string) string, home string) []azureSub {
	dir := cmp.Or(getenv("AZURE_CONFIG_DIR"), filepath.Join(home, ".azure"))
	data, err := os.ReadFile(filepath.Join(expandHome(dir, home), "azureProfile.json"))
	if err != nil {
		return nil
	}
	var prof struct {
		Subscriptions []azureSub `json:"subscriptions"`
	}
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\ufeff")), &prof) != nil {
		return nil
	}
	return prof.Subscriptions
}

// ---- GCP: terraform-provider-google ----

// gcpTarget names the project and region: literals in the block, else the
// environment variables the provider reference lists, in its order. The
// provider does not read gcloud's configured project, so neither does this.
func gcpTarget(x map[string]any, getenv func(string) string) string {
	project := setting(argAt(x, "project"), "project", getenv,
		"GOOGLE_PROJECT", "GOOGLE_CLOUD_PROJECT", "GCLOUD_PROJECT", "CLOUDSDK_CORE_PROJECT")
	region := setting(argAt(x, "region"), "region", getenv,
		"GOOGLE_REGION", "GCLOUD_REGION", "CLOUDSDK_COMPUTE_REGION")
	sa := setting(argAt(x, "impersonate_service_account"), "service account", getenv,
		"GOOGLE_IMPERSONATE_SERVICE_ACCOUNT")
	if project == "" {
		project = "project not set"
	}
	if sa != "" {
		sa = "as " + sa
	}
	return joinDot("GCP "+project, region, sa)
}

// ---- OCI: terraform-provider-oci and the OCI Go SDK ----

// ociTarget names the profile, region and tenancy. The provider reads each
// from its block argument, then TF_VAR_<name>, then OCI_<NAME>; the profile
// defaults to DEFAULT and the rest comes from that profile in the config
// file, then its [DEFAULT] section. Non-key auth (instance principal...)
// uses no profile.
func ociTarget(x map[string]any, getenv func(string) string, home string) string {
	region := setting(argAt(x, "region"), "region", getenv, "TF_VAR_region", "OCI_REGION")
	auth := setting(argAt(x, "auth"), "auth", getenv, "TF_VAR_auth", "OCI_AUTH")
	if auth != "" && !strings.EqualFold(auth, "ApiKey") && !strings.EqualFold(auth, "SecurityToken") {
		return joinDot("OCI "+auth, region)
	}
	pa := argAt(x, "config_file_profile")
	profile := setting(pa, "profile", getenv, "TF_VAR_config_file_profile", "OCI_CONFIG_FILE_PROFILE")
	if pa.from != "" {
		return joinDot("OCI "+profile, region)
	}
	explicit := profile != ""
	if !explicit {
		profile = "DEFAULT"
	}
	sec := map[string]string{}
	if data, err := os.ReadFile(ociConfigPath(explicit, getenv, home)); err == nil {
		secs := iniSections(data)
		// what a named profile leaves out comes from [DEFAULT], as in the SDK
		maps.Copy(sec, secs["DEFAULT"])
		maps.Copy(sec, secs[profile])
	}
	if region == "" {
		region = sec["region"]
	}
	tenancy := setting(argAt(x, "tenancy_ocid"), "tenancy", getenv, "TF_VAR_tenancy_ocid", "OCI_TENANCY_OCID")
	if tenancy == "" {
		tenancy = sec["tenancy"]
	}
	if r := []rune(tenancy); strings.HasPrefix(tenancy, "ocid1.") && len(r) > 8 {
		tenancy = "tenancy …" + string(r[len(r)-8:]) // OCIDs are long; the tail tells them apart
	}
	return joinDot("OCI "+profile, region, tenancy)
}

// ociConfigPath: a named profile is read from ~/.oci/config. Otherwise the
// SDK's default: ~/.oci/config if it exists, else $OCI_CONFIG_FILE, else
// the legacy ~/.oraclebmc/config.
func ociConfigPath(explicit bool, getenv func(string) string, home string) string {
	def := filepath.Join(home, ".oci", "config")
	if explicit {
		return def
	}
	if _, err := os.Stat(def); err == nil {
		return def
	}
	if f := getenv("OCI_CONFIG_FILE"); f != "" {
		return expandHome(f, home)
	}
	return filepath.Join(home, ".oraclebmc", "config")
}
