package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/config"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type secretCommonFlags struct {
	namespace string
	export    bool
	dryRun    bool
	kube      kubeFlags
}

func (f *secretCommonFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&f.namespace, "namespace", "n", "kiln-system", "Target Kubernetes namespace for the Secret")
	cmd.Flags().BoolVar(&f.export, "export", false, "Print the Secret manifest YAML to stdout without applying to a cluster")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "Run server-side dry-run without persisting changes")
	f.kube.bind(cmd.Flags())
}

func newSecretCommand(clientFactory ApplyClientFactory) *cobra.Command {
	secretCmd := &cobra.Command{
		Use:   "secret",
		Short: "Create and manage Kubernetes Secrets for kilnd sources and SOPS decryption",
	}

	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create or update a Kubernetes Secret for Git, OCI, or SOPS age decryption",
	}
	createCmd.AddCommand(
		newSecretCreateGitSSHCommand(clientFactory),
		newSecretCreateGitTokenCommand(clientFactory),
		newSecretCreateOCICommand(clientFactory),
		newSecretCreateSOPSAgeCommand(clientFactory),
	)

	secretCmd.AddCommand(createCmd)
	return secretCmd
}

func newSecretCreateGitSSHCommand(clientFactory ApplyClientFactory) *cobra.Command {
	var (
		common         secretCommonFlags
		privateKeyFile string
		knownHostsFile string
		sshHosts       []string
		passphraseFile string
		passphraseEnv  string
	)

	cmd := &cobra.Command{
		Use:   "git-ssh <name>",
		Short: "Create or update a Git SSH authentication Secret (identity + known_hosts)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == "" {
				return fmt.Errorf("secret name is required")
			}
			if strings.TrimSpace(privateKeyFile) == "" {
				return fmt.Errorf("--private-key-file is required")
			}
			if strings.TrimSpace(knownHostsFile) == "" && len(sshHosts) == 0 {
				return fmt.Errorf("either --known-hosts-file or --ssh-host is required")
			}
			if strings.TrimSpace(knownHostsFile) != "" && len(sshHosts) > 0 {
				return fmt.Errorf("--known-hosts-file and --ssh-host are mutually exclusive")
			}

			keyBytes, err := readSecretFileOrStdin(privateKeyFile, cmd.InOrStdin())
			if err != nil {
				return fmt.Errorf("reading private key: %w", err)
			}
			defer clear(keyBytes)
			if len(bytes.TrimSpace(keyBytes)) == 0 {
				return fmt.Errorf("private key is empty")
			}

			var khBytes []byte
			if strings.TrimSpace(knownHostsFile) != "" {
				khBytes, err = readSecretFileOrStdin(knownHostsFile, cmd.InOrStdin())
				if err != nil {
					return fmt.Errorf("reading known_hosts: %w", err)
				}
			} else {
				khBytes, err = scanSSHHosts(cmd.Context(), sshHosts)
				if err != nil {
					return err
				}
			}
			if len(bytes.TrimSpace(khBytes)) == 0 {
				return fmt.Errorf("known_hosts data is empty")
			}

			stringData := map[string]any{
				"identity":    string(keyBytes),
				"known_hosts": string(khBytes),
			}

			if passphraseFile != "" || passphraseEnv != "" {
				pass, err := readSecretValue(passphraseFile, passphraseEnv, "--passphrase-file", "--passphrase-env", cmd.InOrStdin())
				if err != nil {
					return err
				}
				stringData["identityPassword"] = pass
			}

			node, err := buildSecretNode(name, common.namespace, "Opaque", stringData)
			if err != nil {
				return err
			}
			return emitOrApplySecret(cmd, clientFactory, common, node, name)
		},
	}

	common.bind(cmd)
	cmd.Flags().StringVar(&privateKeyFile, "private-key-file", "", "Path to SSH private key file (use '-' for stdin)")
	cmd.Flags().StringVar(&knownHostsFile, "known-hosts-file", "", "Path to SSH known_hosts file (use '-' for stdin)")
	cmd.Flags().StringArrayVar(&sshHosts, "ssh-host", nil, "SSH host (host or host:port) to scan for host keys when --known-hosts-file is omitted")
	cmd.Flags().StringVar(&passphraseFile, "passphrase-file", "", "Optional path to SSH key passphrase file (use '-' for stdin)")
	cmd.Flags().StringVar(&passphraseEnv, "passphrase-env", "", "Optional environment variable containing the SSH key passphrase")
	return cmd
}

func newSecretCreateGitTokenCommand(clientFactory ApplyClientFactory) *cobra.Command {
	var (
		common    secretCommonFlags
		username  string
		tokenFile string
		tokenEnv  string
	)

	cmd := &cobra.Command{
		Use:   "git-token <name>",
		Short: "Create or update a Git HTTPS token authentication Secret",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == "" {
				return fmt.Errorf("secret name is required")
			}
			token, err := readSecretValue(tokenFile, tokenEnv, "--token-file", "--token-env", cmd.InOrStdin())
			if err != nil {
				return err
			}

			stringData := map[string]any{
				"token": token,
			}
			if u := strings.TrimSpace(username); u != "" {
				stringData["username"] = u
			}

			node, err := buildSecretNode(name, common.namespace, "Opaque", stringData)
			if err != nil {
				return err
			}
			return emitOrApplySecret(cmd, clientFactory, common, node, name)
		},
	}

	common.bind(cmd)
	cmd.Flags().StringVar(&username, "username", "", "Optional Git HTTPS username (e.g. x-access-token)")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Path to file containing the Git API token (use '-' for stdin)")
	cmd.Flags().StringVar(&tokenEnv, "token-env", "", "Environment variable containing the Git API token")
	return cmd
}

func newSecretCreateOCICommand(clientFactory ApplyClientFactory) *cobra.Command {
	var (
		common           secretCommonFlags
		fromDockerConfig string
		server           string
		username         string
		passwordFile     string
		passwordEnv      string
	)

	cmd := &cobra.Command{
		Use:   "oci <name>",
		Short: "Create or update a dockerconfigjson Secret for OCI PackageSources and image pulls",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == "" {
				return fmt.Errorf("secret name is required")
			}

			var dockerConfigJSON string
			if strings.TrimSpace(fromDockerConfig) != "" {
				if server != "" || username != "" || passwordFile != "" || passwordEnv != "" {
					return fmt.Errorf("--from-docker-config cannot be combined with --server, --username, --password-file, or --password-env")
				}
				raw, err := readSecretFileOrStdin(fromDockerConfig, cmd.InOrStdin())
				if err != nil {
					return fmt.Errorf("reading docker config: %w", err)
				}
				defer clear(raw)
				var parsed map[string]any
				if err := json.Unmarshal(raw, &parsed); err != nil {
					return fmt.Errorf("invalid docker config JSON: %w", err)
				}
				if _, ok := parsed["auths"]; !ok {
					return fmt.Errorf("docker config JSON is missing top-level \"auths\" map")
				}
				dockerConfigJSON = string(bytes.TrimSpace(raw))
			} else {
				srv := strings.TrimSpace(server)
				usr := strings.TrimSpace(username)
				if srv == "" {
					return fmt.Errorf("--server is required unless --from-docker-config is set")
				}
				if usr == "" {
					return fmt.Errorf("--username is required unless --from-docker-config is set")
				}
				pass, err := readSecretValue(passwordFile, passwordEnv, "--password-file", "--password-env", cmd.InOrStdin())
				if err != nil {
					return err
				}
				cfg := map[string]any{
					"auths": map[string]any{
						srv: map[string]any{
							"username": usr,
							"password": pass,
							"auth":     base64.StdEncoding.EncodeToString([]byte(usr + ":" + pass)),
						},
					},
				}
				encoded, err := json.Marshal(cfg)
				if err != nil {
					return fmt.Errorf("marshaling dockerconfigjson: %w", err)
				}
				defer clear(encoded)
				dockerConfigJSON = string(encoded)
			}

			node, err := buildSecretNode(name, common.namespace, "kubernetes.io/dockerconfigjson", map[string]any{
				".dockerconfigjson": dockerConfigJSON,
			})
			if err != nil {
				return err
			}
			return emitOrApplySecret(cmd, clientFactory, common, node, name)
		},
	}

	common.bind(cmd)
	cmd.Flags().StringVar(&fromDockerConfig, "from-docker-config", "", "Path to an existing Docker config.json file (use '-' for stdin)")
	cmd.Flags().StringVar(&server, "server", "", "OCI registry host (e.g. ghcr.io)")
	cmd.Flags().StringVar(&username, "username", "", "OCI registry username")
	cmd.Flags().StringVar(&passwordFile, "password-file", "", "Path to file containing the OCI registry password/token (use '-' for stdin)")
	cmd.Flags().StringVar(&passwordEnv, "password-env", "", "Environment variable containing the OCI registry password/token")
	return cmd
}

func newSecretCreateSOPSAgeCommand(clientFactory ApplyClientFactory) *cobra.Command {
	var (
		common    secretCommonFlags
		keyFile   string
		keyEnv    string
		generate  bool
		fromLocal bool
		keyName   string
	)

	cmd := &cobra.Command{
		Use:   "sops-age <name>",
		Short: "Create or update a SOPS age decryption Secret (age.agekey)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == "" {
				return fmt.Errorf("secret name is required")
			}
			if strings.TrimSpace(keyName) == "" {
				keyName = "age.agekey"
			}

			var (
				ageKeyContent string
				publicKey     string
			)
			switch {
			case generate:
				if keyFile != "" || keyEnv != "" || fromLocal {
					return fmt.Errorf("--generate cannot be combined with --key-file, --key-env, or --from-local")
				}
				id, err := age.GenerateX25519Identity()
				if err != nil {
					return fmt.Errorf("generating age identity: %w", err)
				}
				publicKey = id.Recipient().String()
				ageKeyContent = fmt.Sprintf("# public key: %s\n%s\n", publicKey, id.String())
			case fromLocal:
				if keyFile != "" || keyEnv != "" {
					return fmt.Errorf("--from-local cannot be combined with --key-file or --key-env")
				}
				val, err := readLocalSOPSAgeKey()
				if err != nil {
					return err
				}
				ids, err := age.ParseIdentities(strings.NewReader(val))
				if err != nil || len(ids) == 0 {
					return fmt.Errorf("invalid local age private key: expected at least one AGE-SECRET-KEY- identity")
				}
				if x, ok := ids[0].(*age.X25519Identity); ok {
					publicKey = x.Recipient().String()
				}
				ageKeyContent = val
				if !strings.HasSuffix(ageKeyContent, "\n") {
					ageKeyContent += "\n"
				}
			default:
				val, err := readSecretValue(keyFile, keyEnv, "--key-file", "--key-env", cmd.InOrStdin())
				if err != nil {
					return err
				}
				ids, err := age.ParseIdentities(strings.NewReader(val))
				if err != nil || len(ids) == 0 {
					return fmt.Errorf("invalid age private key: expected at least one AGE-SECRET-KEY- identity")
				}
				if x, ok := ids[0].(*age.X25519Identity); ok {
					publicKey = x.Recipient().String()
				}
				ageKeyContent = val
				if !strings.HasSuffix(ageKeyContent, "\n") {
					ageKeyContent += "\n"
				}
			}

			node, err := buildSecretNode(name, common.namespace, "Opaque", map[string]any{
				keyName: ageKeyContent,
			})
			if err != nil {
				return err
			}
			if err := emitOrApplySecret(cmd, clientFactory, common, node, name); err != nil {
				return err
			}
			if publicKey != "" {
				out := cmd.OutOrStdout()
				if common.export {
					// Keep stdout pure valid YAML when --export is set.
					out = cmd.ErrOrStderr()
				}
				_, _ = fmt.Fprintf(out, "age public key: %s\n", publicKey)
			}
			return nil
		},
	}

	common.bind(cmd)
	cmd.Flags().StringVar(&keyFile, "key-file", "", "Path to file containing an age private key (use '-' for stdin)")
	cmd.Flags().StringVar(&keyEnv, "key-env", "", "Environment variable containing an age private key")
	cmd.Flags().BoolVar(&generate, "generate", false, "Generate a new X25519 age keypair and print its public key")
	cmd.Flags().BoolVar(&fromLocal, "from-local", false, "Load the local SOPS age key (SOPS_AGE_KEY, SOPS_AGE_KEY_FILE, ~/.kiln/config.yaml, or ~/.config/sops/age/keys.txt)")
	cmd.Flags().StringVar(&keyName, "key-name", "age.agekey", "Secret data key name for the age private key")
	return cmd
}

func readLocalSOPSAgeKey() (string, error) {
	if raw := strings.TrimSpace(os.Getenv("SOPS_AGE_KEY")); raw != "" {
		return raw, nil
	}
	cfg, err := config.Load()
	if err != nil {
		return "", err
	}
	keyPath := cfg.ResolveSOPSAgeKeyFile("")
	if keyPath == "" {
		return "", fmt.Errorf("no local SOPS age key found (set SOPS_AGE_KEY, SOPS_AGE_KEY_FILE, or sops.ageKeyFile in ~/.kiln/config.yaml)")
	}
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return "", fmt.Errorf("reading local SOPS age key %q: %w", keyPath, err)
	}
	defer clear(raw)
	val := strings.TrimSpace(string(raw))
	if val == "" {
		return "", fmt.Errorf("local SOPS age key %q is empty", keyPath)
	}
	return val, nil
}

func readSecretFileOrStdin(path string, stdin io.Reader) ([]byte, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "-" {
		return io.ReadAll(stdin)
	}
	return os.ReadFile(trimmed)
}

func readSecretValue(filePath, envName, fileFlag, envFlag string, stdin io.Reader) (string, error) {
	hasFile := strings.TrimSpace(filePath) != ""
	hasEnv := strings.TrimSpace(envName) != ""
	if hasFile && hasEnv {
		return "", fmt.Errorf("%s and %s are mutually exclusive", fileFlag, envFlag)
	}
	if !hasFile && !hasEnv {
		return "", fmt.Errorf("either %s or %s is required", fileFlag, envFlag)
	}
	if hasFile {
		raw, err := readSecretFileOrStdin(filePath, stdin)
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", fileFlag, err)
		}
		defer clear(raw)
		val := strings.TrimRight(string(raw), "\r\n")
		if strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("secret value from %s is empty", fileFlag)
		}
		return val, nil
	}
	val, ok := os.LookupEnv(strings.TrimSpace(envName))
	if !ok || strings.TrimSpace(val) == "" {
		return "", fmt.Errorf("environment variable %q is unset or empty", envName)
	}
	return strings.TrimRight(val, "\r\n"), nil
}

func buildSecretNode(name, namespace, secretType string, stringData map[string]any) (*yaml.RNode, error) {
	obj := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
		},
		"type":       secretType,
		"stringData": stringData,
	}
	return pkgmodel.MapToNode(obj)
}

func emitOrApplySecret(
	cmd *cobra.Command,
	clientFactory ApplyClientFactory,
	common secretCommonFlags,
	node *yaml.RNode,
	name string,
) error {
	if common.export {
		rendered, err := node.String()
		if err != nil {
			return fmt.Errorf("rendering Secret YAML: %w", err)
		}
		_, err = io.WriteString(cmd.OutOrStdout(), rendered)
		return err
	}

	client, err := common.kube.client(clientFactory)
	if err != nil {
		return err
	}
	engine := apply.NewEngine(client)
	_, err = engine.Apply(cmd.Context(), []*yaml.RNode{node}, apply.Options{
		Owner:            common.namespace + "/" + name,
		FieldManager:     "kiln-secret",
		DefaultNamespace: common.namespace,
		Force:            true,
		DryRun:           common.dryRun,
		Wait:             false,
	})
	if err != nil {
		return err
	}
	action := "applied"
	if common.dryRun {
		action = "validated (dry-run)"
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "secret %s/%s %s\n", common.namespace, name, action)
	return err
}

var errHostKeyCaptured = errors.New("cli: ssh host key captured")

func scanSSHHosts(ctx context.Context, hosts []string) ([]byte, error) {
	var lines []string
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	for _, rawHost := range hosts {
		host := strings.TrimSpace(rawHost)
		if host == "" {
			continue
		}
		addr := host
		if _, _, err := net.SplitHostPort(addr); err != nil {
			addr = net.JoinHostPort(host, "22")
		}
		var captured ssh.PublicKey
		cfg := &ssh.ClientConfig{
			User: "git",
			HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
				captured = key
				return errHostKeyCaptured
			},
			Timeout: 10 * time.Second,
		}
		rawConn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("scanning ssh host key for %q: %w", addr, err)
		}
		sshConn, _, _, hsErr := ssh.NewClientConn(rawConn, addr, cfg)
		if sshConn != nil {
			_ = sshConn.Close()
		}
		_ = rawConn.Close()
		if captured == nil {
			return nil, fmt.Errorf("scanning ssh host key for %q: %w", addr, hsErr)
		}
		lines = append(lines, knownhosts.Line([]string{knownhosts.Normalize(addr)}, captured))
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("no valid --ssh-host entries provided")
	}
	return []byte(strings.Join(lines, "\n") + "\n"), nil
}
