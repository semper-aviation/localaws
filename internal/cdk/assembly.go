package cdk

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// cloudAssembly is the part of a cloud assembly's manifest.json read here.
type cloudAssembly struct {
	Artifacts map[string]struct {
		Type        string `json:"type"`
		Environment string `json:"environment"`
		Properties  struct {
			TemplateFile  string `json:"templateFile"`
			StackName     string `json:"stackName"`
			DirectoryName string `json:"directoryName"`
		} `json:"properties"`
	} `json:"artifacts"`
}

// assetManifest is a stack's <stack>.assets.json: where each asset came from.
type assetManifest struct {
	Files map[string]struct {
		Source struct {
			Path string `json:"path"`
		} `json:"source"`
	} `json:"files"`
	DockerImages map[string]struct {
		Source struct {
			Directory string `json:"directory"`
		} `json:"source"`
	} `json:"dockerImages"`
}

// readAssembly reads the stacks of the cloud assembly in dir, in name order.
// Its manifest.json says which templates are current (a reused output
// directory can hold stale ones), and where a stage's nested assembly is.
// A directory without one is read as plain *.template.json files, plus the
// assemblies in its subdirectories: a project with several CDK apps
// synthesizes each into its own. A stack two apps share (a networking
// stack, say) is read once, from the first.
func readAssembly(dir string, opts Options) ([]*stack, error) {
	var stacks []*stack
	if err := readAssemblyDir(dir, dir, opts, &stacks, 0); err != nil {
		return nil, err
	}
	sort.SliceStable(stacks, func(i, j int) bool { return stacks[i].name < stacks[j].name })
	return slices.CompactFunc(stacks, func(a, b *stack) bool { return a.name == b.name }), nil
}

func readAssemblyDir(root, dir string, opts Options, stacks *[]*stack, depth int) error {
	if depth > 8 {
		return fmt.Errorf("%s: cloud assemblies nested too deeply", dir)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if errors.Is(err, fs.ErrNotExist) {
		files, err := filepath.Glob(filepath.Join(dir, "*.template.json"))
		if err != nil {
			return err
		}
		for _, file := range files {
			name := strings.TrimSuffix(filepath.Base(file), ".template.json")
			if strings.HasSuffix(name, ".nested") {
				continue // read through the parent, not on its own
			}
			if err := addStack(root, dir, name, file, "", opts, stacks); err != nil {
				return err
			}
		}
		if depth > 0 {
			return nil
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			sub := filepath.Join(dir, e.Name())
			if _, err := os.Stat(filepath.Join(sub, "manifest.json")); e.IsDir() && err == nil {
				if err := readAssemblyDir(root, sub, opts, stacks, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	var assembly cloudAssembly
	if err := json.Unmarshal(raw, &assembly); err != nil {
		return fmt.Errorf("%s: %w", filepath.Join(dir, "manifest.json"), err)
	}
	for id, a := range assembly.Artifacts {
		switch a.Type {
		case "aws:cloudformation:stack":
			name := a.Properties.StackName
			if name == "" {
				name = id
			}
			file := filepath.Join(dir, a.Properties.TemplateFile)
			if err := addStack(root, dir, name, file, a.Environment, opts, stacks); err != nil {
				return err
			}
		case "cdk:cloud-assembly":
			if a.Properties.DirectoryName != "" {
				if err := readAssemblyDir(root, filepath.Join(dir, a.Properties.DirectoryName), opts, stacks, depth+1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func addStack(root, dir, name, file, environment string, opts Options, stacks *[]*stack) error {
	if opts.Stacks != "" {
		if ok, _ := path.Match(opts.Stacks, name); !ok {
			return nil
		}
	}
	st := &stack{name: name, file: file, dir: dir, account: opts.AccountID, region: opts.Region, byID: map[string]*resource{}}
	if opts.AssemblyDir != "" {
		st.dir = filepath.Join(opts.AssemblyDir, rel(root, dir))
	}
	// aws://<account>/<region>, or unknown-account/unknown-region for an
	// environment-agnostic stack.
	if rest, ok := strings.CutPrefix(environment, "aws://"); ok {
		account, region, _ := strings.Cut(rest, "/")
		if account != "" && account != "unknown-account" {
			st.account = account
		}
		if region != "" && region != "unknown-region" {
			st.region = region
		}
	}
	resources, err := readTemplate(file)
	if err != nil {
		return err
	}
	st.resources = resources
	for i := range st.resources {
		st.byID[st.resources[i].id] = &st.resources[i]
	}
	assets := strings.TrimSuffix(file, ".template.json") + ".assets.json"
	if raw, err := os.ReadFile(assets); err == nil {
		if err := json.Unmarshal(raw, &st.assets); err != nil {
			return fmt.Errorf("%s: %w", assets, err)
		}
	}
	*stacks = append(*stacks, st)
	return nil
}

// readTemplate reads a template's resources in the order the file lists
// them, which decides the order of a rule's or a queue's equals.
func readTemplate(file string) ([]resource, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var top struct {
		Resources json.RawMessage `json:"Resources"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if len(top.Resources) == 0 || string(top.Resources) == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(top.Resources))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("%s: Resources is not an object", file)
	}
	var out []resource
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		id, _ := tok.(string)
		var r struct {
			Type       string          `json:"Type"`
			Properties json.RawMessage `json:"Properties"`
			Metadata   json.RawMessage `json:"Metadata"`
		}
		if err := dec.Decode(&r); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", file, id, err)
		}
		res := resource{id: id, Type: r.Type}
		if err := decodeNumbers(r.Properties, &res.props); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", file, id, err)
		}
		if err := decodeNumbers(r.Properties, &res.rawProps); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", file, id, err)
		}
		if err := decodeNumbers(r.Metadata, &res.metadata); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", file, id, err)
		}
		out = append(out, res)
	}
	return out, nil
}

// decodeNumbers keeps numbers as written, so "300" stays "300" in a
// variable rather than becoming a float.
func decodeNumbers(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(v)
}

// resolve evaluates the intrinsics a CDK template uses where localaws
// needs a value: Ref, Fn::GetAtt, Fn::Join and Fn::Sub over queues,
// functions, buckets and pseudo parameters. Anything else does not resolve
// and the caller decides whether that matters.
func (st *stack) resolve(v any) (string, bool) {
	switch v := v.(type) {
	case string:
		return v, true
	case json.Number:
		return v.String(), true
	case map[string]any:
		if ref, ok := v["Ref"]; ok {
			name, _ := ref.(string)
			return st.ref(name)
		}
		if att, ok := v["Fn::GetAtt"]; ok {
			var id, attribute string
			switch att := att.(type) {
			case []any:
				if len(att) == 2 {
					id, _ = att[0].(string)
					attribute, _ = att[1].(string)
				}
			case string:
				id, attribute, _ = strings.Cut(att, ".")
			}
			return st.getAtt(id, attribute)
		}
		if join, ok := v["Fn::Join"].([]any); ok {
			if len(join) != 2 {
				return "", false
			}
			separator, ok := join[0].(string)
			parts, isList := join[1].([]any)
			if !ok || !isList {
				return "", false
			}
			resolved := make([]string, len(parts))
			for i, part := range parts {
				if resolved[i], ok = st.resolve(part); !ok {
					return "", false
				}
			}
			return strings.Join(resolved, separator), true
		}
		if sub, ok := v["Fn::Sub"]; ok {
			return st.sub(sub)
		}
	}
	return "", false
}

func (st *stack) ref(name string) (string, bool) {
	switch name {
	case "AWS::Partition":
		return "aws", true
	case "AWS::Region":
		return st.region, st.region != ""
	case "AWS::AccountId":
		return st.account, st.account != ""
	case "AWS::URLSuffix":
		return "amazonaws.com", true
	case "AWS::StackName":
		return st.name, true
	}
	r := st.byID[name]
	if r == nil {
		return "", false
	}
	switch r.Type {
	case "AWS::SQS::Queue":
		if q, ok := r.props["QueueName"].(string); ok {
			return queueURLMarker(q), true
		}
	case "AWS::Lambda::Function":
		if fn, ok := r.props["FunctionName"].(string); ok {
			return fn, true
		}
	case "AWS::S3::Bucket":
		if b, ok := r.props["BucketName"].(string); ok {
			return b, true
		}
	}
	return "", false
}

func (st *stack) getAtt(id, attribute string) (string, bool) {
	r := st.byID[id]
	if r == nil {
		return "", false
	}
	switch r.Type {
	case "AWS::SQS::Queue":
		name, ok := r.props["QueueName"].(string)
		if !ok {
			return "", false
		}
		switch attribute {
		case "Arn":
			return fmt.Sprintf("arn:aws:sqs:%s:%s:%s", st.region, st.account, name), true
		case "QueueName":
			return name, true
		case "QueueUrl":
			return queueURLMarker(name), true
		}
	case "AWS::Lambda::Function":
		if name, ok := r.props["FunctionName"].(string); ok && attribute == "Arn" {
			return fmt.Sprintf("arn:aws:lambda:%s:%s:function:%s", st.region, st.account, name), true
		}
	case "AWS::S3::Bucket":
		if name, ok := r.props["BucketName"].(string); ok && attribute == "Arn" {
			return "arn:aws:s3:::" + name, true
		}
	}
	return "", false
}

// sub evaluates Fn::Sub: "${Name}" is a Ref (or one of the given
// variables), "${Id.Attribute}" a GetAtt and "${!Literal}" the text
// "${Literal}".
func (st *stack) sub(v any) (string, bool) {
	var template string
	vars := map[string]any{}
	switch v := v.(type) {
	case string:
		template = v
	case []any:
		if len(v) != 2 {
			return "", false
		}
		var ok bool
		if template, ok = v[0].(string); !ok {
			return "", false
		}
		if vars, ok = v[1].(map[string]any); !ok {
			return "", false
		}
	default:
		return "", false
	}
	var out strings.Builder
	for {
		start := strings.Index(template, "${")
		if start < 0 {
			out.WriteString(template)
			return out.String(), true
		}
		end := strings.Index(template[start:], "}")
		if end < 0 {
			out.WriteString(template)
			return out.String(), true
		}
		out.WriteString(template[:start])
		name := template[start+2 : start+end]
		template = template[start+end+1:]
		if literal, ok := strings.CutPrefix(name, "!"); ok {
			out.WriteString("${" + literal + "}")
			continue
		}
		var value string
		var ok bool
		if given, isVar := vars[name]; isVar {
			value, ok = st.resolve(given)
		} else if id, attribute, isAtt := strings.Cut(name, "."); isAtt {
			value, ok = st.getAtt(id, attribute)
		} else {
			value, ok = st.ref(name)
		}
		if !ok {
			return "", false
		}
		out.WriteString(value)
	}
}
