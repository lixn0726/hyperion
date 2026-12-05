package quickjs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fastschema/qjs"
	"hyperion"
)

const (
	maxHTTPBridgeResponseBytes = 4 << 20
	bridgeHTTPClientTimeout    = 30 * time.Second
)

type bridgeEnvelope struct {
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Denied bool   `json:"denied,omitempty"`
	Error  string `json:"error,omitempty"`
}

// bindSandboxEnvironment hardens the QuickJS global scope, binds streaming
// console methods, and exposes globalThis.host backed by HostBridge.
func bindSandboxEnvironment(
	execCtx context.Context,
	rt *qjs.Runtime,
	bridge *hyperion.HostBridge,
	req hyperion.ExecRequest,
	stdoutCap *streamCapture,
	stderrCap *streamCapture,
) error {
	ctx := rt.Context()

	ctx.SetFunc("__hyperion_console_write", func(this *qjs.This) (*qjs.Value, error) {
		args := this.Args()
		if len(args) < 2 {
			return ctx.NewUndefined(), nil
		}
		stream := args[0].String()
		text := args[1].String()
		if stream == "stderr" {
			stderrCap.WriteString(text)
		} else {
			stdoutCap.WriteString(text)
		}
		return ctx.NewUndefined(), nil
	})

	ctx.SetFunc("__hyperion_host_call", func(this *qjs.This) (*qjs.Value, error) {
		args := this.Args()
		if len(args) == 0 {
			return ctx.NewString(marshalBridgeError(false, "capability is required")), nil
		}
		capability := strings.TrimSpace(args[0].String())
		rawArgs := json.RawMessage(`{}`)
		if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNull() {
			if raw := strings.TrimSpace(args[1].String()); raw != "" {
				rawArgs = json.RawMessage(raw)
			}
		}

		payload := invokeBridge(execCtx, bridge, req, capability, rawArgs)
		return ctx.NewString(payload), nil
	})

	val, err := rt.Eval("<hyperion-bootstrap>", qjs.Code(bootstrapJS))
	if val != nil {
		val.Free()
	}
	if err != nil {
		return fmt.Errorf("bootstrap quickjs environment: %w", err)
	}
	return nil
}

func invokeBridge(
	ctx context.Context,
	bridge *hyperion.HostBridge,
	req hyperion.ExecRequest,
	capability string,
	rawArgs json.RawMessage,
) string {
	if bridge != nil {
		return invokeBridgeDirect(ctx, bridge, req.BridgeAuth, capability, rawArgs)
	}
	if strings.TrimSpace(req.BridgeAddr) != "" {
		return invokeBridgeHTTP(ctx, req.BridgeAddr, req.BridgeAuth, capability, rawArgs)
	}
	return marshalBridgeError(false, "host bridge is not configured")
}

func invokeBridgeDirect(
	ctx context.Context,
	bridge *hyperion.HostBridge,
	bearerToken string,
	capability string,
	rawArgs json.RawMessage,
) string {
	res, err := bridge.InvokeDirect(ctx, bearerToken, capability, rawArgs)
	if err != nil {
		denied, msg := classifyDirectBridgeError(err)
		return marshalBridgeError(denied, msg)
	}
	return marshalBridgeResult(res)
}

func classifyDirectBridgeError(err error) (denied bool, msg string) {
	if err == nil {
		return false, ""
	}
	text := err.Error()
	if strings.HasPrefix(text, "capability ") {
		if _, reason, ok := strings.Cut(text, " denied: "); ok {
			return true, reason
		}
	}
	return false, text
}

func invokeBridgeHTTP(
	ctx context.Context,
	bridgeAddr string,
	bearerToken string,
	capability string,
	rawArgs json.RawMessage,
) string {
	if err := validateLoopbackBridgeURL(bridgeAddr); err != nil {
		return marshalBridgeError(false, err.Error())
	}
	if len(bytes.TrimSpace(rawArgs)) == 0 {
		rawArgs = json.RawMessage(`{}`)
	}

	reqBody, err := json.Marshal(struct {
		Capability string          `json:"capability"`
		Args       json.RawMessage `json:"args"`
	}{
		Capability: capability,
		Args:       rawArgs,
	})
	if err != nil {
		return marshalBridgeError(false, fmt.Sprintf("marshal bridge request: %v", err))
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, bridgeAddr, bytes.NewReader(reqBody))
	if err != nil {
		return marshalBridgeError(false, fmt.Sprintf("create bridge request: %v", err))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if token := strings.TrimSpace(bearerToken); token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+token)
	}

	client := &http.Client{Timeout: bridgeHTTPClientTimeout}
	resp, err := client.Do(httpReq)
	if err != nil {
		return marshalBridgeError(false, err.Error())
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBridgeResponseBytes))
	if err != nil {
		return marshalBridgeError(false, fmt.Sprintf("read bridge response: %v", err))
	}

	var env bridgeEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return marshalBridgeError(false, fmt.Sprintf("invalid bridge response (%s)", resp.Status))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !env.OK {
		errMsg := env.Error
		if errMsg == "" {
			errMsg = resp.Status
		}
		return marshalBridgeError(env.Denied, errMsg)
	}
	return marshalBridgeResult(env.Result)
}

func validateLoopbackBridgeURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid bridge URL: %w", err)
	}
	if u.Scheme != "http" {
		return errors.New("bridge URL must use http scheme on loopback")
	}
	host := strings.ToLower(u.Hostname())
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return fmt.Errorf("bridge URL host %q is not loopback", host)
	}
	return nil
}

func marshalBridgeResult(result any) string {
	encoded, err := json.Marshal(bridgeEnvelope{OK: true, Result: result})
	if err != nil {
		return marshalBridgeError(false, fmt.Sprintf("marshal bridge result: %v", err))
	}
	return string(encoded)
}

func marshalBridgeError(denied bool, errMsg string) string {
	encoded, err := json.Marshal(bridgeEnvelope{OK: false, Denied: denied, Error: errMsg})
	if err != nil {
		return `{"ok":false,"error":"bridge error"}`
	}
	return string(encoded)
}

const bootstrapJS = `(() => {
  const writeStream = globalThis.__hyperion_console_write;
  const rawHostCall = globalThis.__hyperion_host_call;
  delete globalThis.__hyperion_console_write;
  delete globalThis.__hyperion_host_call;

  // Strip QuickJS host/OS globals so scripts cannot probe local environment.
  for (const name of ["std", "os", "bjson", "scriptArgs", "print", "Bun", "process", "require", "fetch"]) {
    try {
      delete globalThis[name];
    } catch {
      globalThis[name] = undefined;
    }
  }

  function formatArg(val) {
    if (typeof val === "string") return val;
    if (val === undefined) return "undefined";
    if (val === null) return "null";
    if (typeof val === "symbol") return val.toString();
    if (typeof val === "function") return "[Function" + (val.name ? ": " + val.name : "") + "]";
    if (val instanceof Error) {
      return val.stack ? String(val.stack) : (val.name + ": " + val.message);
    }
    if (typeof val === "object") {
      try {
        const seen = new WeakSet();
        return JSON.stringify(val, (_k, v) => {
          if (typeof v === "bigint") return v.toString();
          if (typeof v === "object" && v !== null) {
            if (seen.has(v)) return "[Circular]";
            seen.add(v);
          }
          return v;
        });
      } catch {
        return String(val);
      }
    }
    return String(val);
  }

  function emit(stream, args) {
    const parts = [];
    for (let i = 0; i < args.length; i++) {
      parts.push(formatArg(args[i]));
    }
    writeStream(stream, parts.join(" ") + "\n");
  }

  globalThis.console = Object.freeze({
    log: (...args) => emit("stdout", args),
    info: (...args) => emit("stdout", args),
    debug: (...args) => emit("stdout", args),
    warn: (...args) => emit("stderr", args),
    error: (...args) => emit("stderr", args),
  });

  async function invokeHost(capability, args) {
    const cap = String(capability ?? "").trim();
    if (!cap) {
      throw new Error("HostCallError: capability is required");
    }
    let normalized = args;
    if (cap === "mcp.describe" && typeof normalized === "string") {
      normalized = { query: normalized };
    }
    const serialized = JSON.stringify(normalized ?? {});
    const raw = rawHostCall(cap, serialized);
    let payload;
    try {
      payload = JSON.parse(raw);
    } catch {
      throw new Error("HostCallError: invalid host bridge response");
    }
    if (!payload || !payload.ok) {
      const prefix = payload && payload.denied ? "HostDeniedError: " : "HostCallError: ";
      throw new Error(prefix + ((payload && payload.error) || "host call failed"));
    }
    return payload.result;
  }

  const ignoredProxyProps = new Set([
    "then",
    "catch",
    "finally",
    "toJSON",
    "valueOf",
    "constructor",
    "prototype",
    "__proto__",
  ]);

  function makeNamespaceProxy(prefix) {
    const target = function (...callArgs) {
      if (!prefix) {
        throw new TypeError("host is not directly callable; use host.call(...) or host.<namespace>.<method>(...)");
      }
      return invokeHost(prefix, callArgs[0]);
    };

    return new Proxy(target, {
      get(_t, prop) {
        if (typeof prop === "symbol") {
          if (prop === Symbol.toStringTag) {
            return prefix ? "HostNamespace(" + prefix + ")" : "HostBridge";
          }
          return undefined;
        }
        if (prop === "toString") {
          return () => (prefix ? "[HostNamespace " + prefix + "]" : "[HostBridge]");
        }
        if (ignoredProxyProps.has(prop)) {
          return undefined;
        }
        if (!prefix && prop === "call") {
          return invokeHost;
        }
        const nextPrefix = prefix ? prefix + "." + prop : prop;
        return makeNamespaceProxy(nextPrefix);
      },
      apply(_t, _thisArg, argList) {
        if (!prefix) {
          throw new TypeError("host is not directly callable; use host.call(...) or host.<namespace>.<method>(...)");
        }
        return invokeHost(prefix, argList[0]);
      },
    });
  }

  globalThis.host = makeNamespaceProxy("");
})();
`
