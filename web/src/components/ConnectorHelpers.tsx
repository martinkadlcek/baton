import { useState } from "react";
import { api, type Connector, type HostKeyInfo, type SSHKeyInfo, type TelegramChat, type TelegramPanel } from "../api";
import { timeAgo, useQuery } from "../lib";
import { withStepUp } from "../stepup";
import { ConfirmButton } from "./ConfirmButton";
import { CopyButton } from "./CopyButton";
import { DigestSwitch } from "./DigestSwitch";

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

/**
 * Telegram: anyone can message a bot, so the server issues a one-time word; the owner sends it to
 * the bot and only chats that sent that word are listed (getUpdates). The picked chat_id is stored.
 */
export function TelegramChatPicker({ c, onChanged }: { c: Connector; onChanged: () => void }) {
  const [word, setWord] = useState<string | null>(null);
  const [chats, setChats] = useState<TelegramChat[] | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const start = async () => {
    setBusy(true);
    setError(null);
    setChats(null);
    try {
      setWord((await api.telegramWord()).word);
    } catch (e) {
      setError(errText(e));
    } finally {
      setBusy(false);
    }
  };
  const find = async () => {
    setBusy(true);
    setError(null);
    try {
      const found = (await api.telegramChats()).chats;
      setChats(found);
      if (found.length > 0) setWord(null); // the word is used up
    } catch (e) {
      setError(errText(e));
    } finally {
      setBusy(false);
    }
  };
  const pick = async (ch: TelegramChat) => {
    setBusy(true);
    setError(null);
    try {
      // The user who sent the word is recorded with the chat: in a group only that user is obeyed.
      await api.configureConnector(c.name, { chat_id: ch.id, user_id: ch.user_id ?? "" });
      setChats(null);
      setWord(null);
      onChanged();
    } catch (e) {
      setError(errText(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="helper" data-testid="telegram-helper">
      <div className="helper__row">
        <span className="muted">
          {c.config.chat_id ? (
            <>
              Chat ID <span className="mono">{c.config.chat_id}</span>
            </>
          ) : (
            "No chat ID yet: message your bot first, then:"
          )}
        </span>
        <button className="btn btn--sm" disabled={busy || !c.secret_set} onClick={() => void start()} title={c.secret_set ? undefined : "paste the bot token first"}>
          Find my chat ID
        </button>
      </div>
      {word && (
        <div className="helper__row" data-testid="telegram-word">
          <span>
            Send this word to your bot in Telegram (valid 15 minutes, one use): <span className="mono">{word}</span>
          </span>
          <CopyButton text={word} label="Copy the word" />
          <button className="btn btn--primary btn--sm" disabled={busy} onClick={() => void find()}>
            {busy ? "Looking…" : "I sent it, find my chat"}
          </button>
        </div>
      )}
      {chats !== null &&
        (chats.length === 0 ? (
          <p className="empty">Not seen yet. Send the word above to your bot (open the bot, press Start if asked), then press I sent it again.</p>
        ) : (
          <ul className="helper__list" aria-label="Chats that messaged the bot">
            {chats.map((ch) => (
              <li key={`${ch.id}/${ch.user_id ?? ""}`}>
                <span>
                  {ch.title || "(no name)"} <span className="muted">· {ch.type}</span> <span className="mono muted">{ch.id}</span>
                  {ch.sender && (
                    <>
                      {" "}
                      <span className="muted">· sent by</span> {ch.sender}
                    </>
                  )}
                </span>
                <button
                  className="btn btn--primary btn--sm"
                  disabled={busy}
                  onClick={() => void pick(ch)}
                  aria-label={`Use chat ${ch.title || ch.id}${ch.sender ? ` as ${ch.sender}` : ""}`}
                >
                  Use this chat
                </button>
              </li>
            ))}
          </ul>
        ))}
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </div>
  );
}

/** Telegram, two-way: whether Baton listens, what it ignored, and which notifications it sends. */
export function TelegramTwoWay({ c }: { c: Connector }) {
  const q = useQuery(() => api.telegramPanel(), [c.config.chat_id, c.secret_set]);
  const [panel, setPanel] = useState<TelegramPanel | null>(null);
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const p = panel ?? q.data ?? null;
  if (!p) return null;
  const flip = async (kind: string, on: boolean) => {
    setBusy(kind);
    setError(null);
    setPanel({ ...p, switches: { ...p.switches, [kind]: on } }); // shown at once; the server's answer replaces it
    try {
      setPanel(await api.telegramNotify(kind, on));
    } catch (e) {
      setPanel(p);
      setError(errText(e));
    } finally {
      setBusy(null);
    }
  };
  return (
    <div className="helper" data-testid="telegram-twoway">
      <div className="helper__row">
        <span className="muted">
          Baton reads your messages to the bot: <span data-testid="telegram-state">{p.state}</span>
        </span>
      </div>
      <div className="helper__row" data-testid="telegram-ignored">
        <span>
          Ignored: <strong>{p.ignored}</strong> {p.ignored === 1 ? "message" : "messages"} from other chats or people
        </span>
        <span className="muted">never answered{p.ignored_last ? `, last ${timeAgo(p.ignored_last)}` : ""}</span>
      </div>
      <fieldset className="helper__switches">
        <legend>Tell me when</legend>
        {p.kinds.map((k) => (
          <label key={k} className="helper__switch">
            <input type="checkbox" checked={p.switches[k] ?? false} disabled={busy !== null} onChange={(e) => void flip(k, e.target.checked)} data-testid={`telegram-notify-${k}`} />
            <span>{p.labels[k] ?? k}</span>
          </label>
        ))}
      </fieldset>
      <TelegramQuiet p={p} onChange={setPanel} />
      <TelegramAutostart p={p} onChange={setPanel} />
      <TelegramReviews p={p} onChange={setPanel} />
      <DigestSwitch />
      <p className="muted helper__hint">At most 20 messages an hour; a burst is one message. In a group, every member sees the replies.</p>
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </div>
  );
}

/**
 * Quiet (T-66): mute everything but decisions and alerts for a while, like /quiet in the chat. It only
 * reduces what Baton sends, so it needs no passkey.
 */
function TelegramQuiet({ p, onChange }: { p: TelegramPanel; onChange: (p: TelegramPanel) => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const act = async (call: () => Promise<TelegramPanel>) => {
    setBusy(true);
    setError(null);
    try {
      onChange(await call());
    } catch (e) {
      setError(errText(e));
    } finally {
      setBusy(false);
    }
  };
  const until = p.quiet_until ? new Date(p.quiet_until) : null;
  return (
    <div className="helper__row" data-testid="telegram-quiet" data-on={until !== null}>
      <span>
        {until ? (
          <>
            <strong data-testid="telegram-quiet-state">
              Quiet until {until.toLocaleString(undefined, { weekday: "short", hour: "2-digit", minute: "2-digit" })}
            </strong>{" "}
            <span className="muted">only decisions and alerts come through; the rest is summarised when the quiet ends, not lost</span>
          </>
        ) : (
          <span className="muted" data-testid="telegram-quiet-state">
            Need a break? Quiet mutes everything but decisions and alerts and sums up the rest when it ends (also /quiet in the chat).
          </span>
        )}
      </span>
      {until ? (
        <button type="button" className="btn btn--sm" disabled={busy} onClick={() => void act(api.telegramQuietEnd)} data-testid="telegram-quiet-end">
          End quiet
        </button>
      ) : (
        <button type="button" className="btn btn--sm" disabled={busy} onClick={() => void act(() => api.telegramQuiet(8))} data-testid="telegram-quiet-8h">
          Quiet for 8 hours
        </button>
      )}
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </div>
  );
}

/**
 * "Tasks from Telegram may start on their own": authority to run work, given in advance from here.
 * Off by default. Turning it on needs a session signed in with a passkey; turning it off takes authority
 * away and does not. Baton tells you on Telegram whichever way it changes. Even on, #security and #prod
 * tasks, projects whose agents are held (Projects view) and every Mac project wait for Run.
 */
function TelegramAutostart({ p, onChange }: { p: TelegramPanel; onChange: (p: TelegramPanel) => void }) {
  const [error, setError] = useState<string | null>(null);
  const set = async (on: boolean) => {
    setError(null);
    try {
      onChange(await withStepUp(() => api.telegramAutostart(on)));
    } catch (e) {
      setError(errText(e));
      throw e; // the confirmation dialog shows it too
    }
  };
  return (
    <div className="helper__row" data-testid="telegram-autostart" data-on={p.autostart}>
      <span>
        <strong data-testid="telegram-autostart-state">{p.autostart ? "Tasks from Telegram may start on their own" : "Tasks from Telegram wait for Run in the browser"}</strong>
        <span className="muted">
          {" "}
          {p.autostart
            ? "in server projects whose agents are allowed, within the dispatcher's limits (never #security or #prod). Held projects stay held; tasks for Mac projects are always held. Turning it off takes no passkey; tasks already filed keep their state (use Hold agents on the Projects page to stop them)."
            : "Turn this on to let a task you file from Telegram start without pressing Run."}
        </span>
      </span>
      {p.autostart ? (
        <button type="button" className="btn btn--sm" onClick={() => void set(false).catch(() => undefined)} data-testid="telegram-autostart-off">
          Turn off
        </button>
      ) : (
        <ConfirmButton
          label="Turn on autostart"
          title="Let tasks from Telegram start on their own?"
          sentence="From now on a task you file from Telegram into a server project whose agents are allowed starts without Run, within the dispatcher's limits (never for #security or #prod); tasks for Mac projects stay held. Turning this on needs your passkey sign-in, and Baton sends you a message on Telegram."
          confirmLabel="Turn on"
          danger={false}
          onConfirm={() => set(true)}
        />
      )}
      {error && p.autostart && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </div>
  );
}

/**
 * "Reviews from Telegram": authority to merge approved results and to send work back from the chat. Off by
 * default; turning it on takes a fresh passkey check, turning it off does not.
 */
function TelegramReviews({ p, onChange }: { p: TelegramPanel; onChange: (p: TelegramPanel) => void }) {
  const [error, setError] = useState<string | null>(null);
  const set = async (on: boolean) => {
    setError(null);
    try {
      onChange(await withStepUp(() => api.telegramReviews(on)));
    } catch (e) {
      setError(errText(e));
      throw e; // the confirmation dialog shows it too
    }
  };
  return (
    <div className="helper__row" data-testid="telegram-reviews" data-on={p.reviews}>
      <span>
        <strong>{p.reviews ? "You can merge and send back results from Telegram" : "Telegram only shows results"}</strong>
        <span className="muted">
          {" "}
          {p.reviews
            ? "Only results that Merge all approved would take, at most 20 a day, each with a second tap. Sending /stop turns this off too."
            : "Send /review to look through them. Turn this on to merge approved ones, send work back and retry failed tasks there."}
        </span>
      </span>
      {p.reviews ? (
        <button type="button" className="btn btn--sm" onClick={() => void set(false).catch(() => undefined)} data-testid="telegram-reviews-off">
          Turn off
        </button>
      ) : (
        <ConfirmButton
          label="Turn on reviews"
          title="Merge and send back results from Telegram?"
          sentence="Anyone holding your unlocked Telegram could then merge results that passed the checks and the AI review, at most 20 a day. Production branches, protected files and tasks tagged #security, #prod, #data or #needs-* still wait for you here."
          confirmLabel="Turn on"
          danger={false}
          onConfirm={() => set(true)}
        />
      )}
      {error && p.reviews && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </div>
  );
}

/** "ssh-rsa (4096 bits)", "ssh-ed25519": the key type Baton would pin, as ssh-keyscan names it. */
function keyLabel(k: HostKeyInfo): string {
  return k.bits ? `${k.type} (${k.bits} bits)` : (k.type ?? "");
}

/**
 * Forgejo: Baton's SSH key (generated on the server; only the public key is shown) and the
 * host-key pin. The person pastes the fingerprint Forgejo shows; the server scans ports 22 and
 * 2222 (ed25519, ecdsa or rsa of at least 3072 bits; ed25519 preferred) and the one whose key
 * matches is offered for pinning, with the key type and fingerprint to confirm.
 */
export function ForgejoSSH({ c, onChanged }: { c: Connector; onChanged: () => void }) {
  const [key, setKey] = useState<SSHKeyInfo | null>(null);
  const [fp, setFp] = useState("");
  const [scan, setScan] = useState<{ host: string; keys: HostKeyInfo[] } | null>(null);
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  const run = async (what: string, fn: () => Promise<void>) => {
    setBusy(what);
    setError(null);
    try {
      await fn();
    } catch (e) {
      setError(errText(e));
    } finally {
      setBusy(null);
    }
  };
  const match = scan?.keys.find((k) => k.matches) ?? null;

  return (
    <div className="helper" data-testid="forgejo-helper">
      <div className="helper__row">
        <span className="muted">Baton's SSH key for git over SSH</span>
        <button className="btn btn--sm" disabled={busy !== null} onClick={() => void run("key", async () => setKey(await api.forgejoSSHKey()))}>
          {key ? "Show again" : "Generate or show SSH key"}
        </button>
      </div>
      {key && (
        <div className="cmdblock" data-testid="ssh-public-key">
          <pre className="mono">{key.public_key}</pre>
          <CopyButton text={key.public_key} label="Copy the SSH public key" />
          <p className="muted helper__hint">
            {key.created ? "New key generated on the server. " : ""}Add it to the Forgejo bot user: Settings, SSH / GPG keys, Add key (not a deploy key).
          </p>
        </div>
      )}

      <form
        className="helper__row"
        onSubmit={(e) => {
          e.preventDefault();
          void run("scan", async () => setScan(await api.scanHostKeys("", fp)));
        }}
      >
        <label className="sr-only" htmlFor="forgejo-fp">
          Forgejo SSH host key fingerprint
        </label>
        <input
          id="forgejo-fp"
          className="field mono"
          placeholder="SHA256:… from Forgejo's admin page"
          value={fp}
          onChange={(e) => setFp(e.target.value)}
          data-testid="hostkey-fp"
        />
        <button className="btn btn--sm" type="submit" disabled={busy !== null || fp.trim() === ""}>
          {busy === "scan" ? "Scanning…" : "Find the port"}
        </button>
      </form>
      {c.config.ssh_host_fp && !scan && (
        <p className="muted helper__hint">
          Pinned: <span className="mono">{c.config.ssh_host_fp}</span>
        </p>
      )}
      {scan && (
        <div data-testid="hostkey-scan">
          <table className="table helper__table">
            <thead>
              <tr>
                <th>Port on {scan.host}</th>
                <th>Key type</th>
                <th>Fingerprint</th>
                <th>Matches</th>
              </tr>
            </thead>
            <tbody>
              {scan.keys.map((k) => (
                <tr key={k.port} data-match={k.matches}>
                  <td className="mono">{k.port}</td>
                  <td className="mono" data-testid="hostkey-type">{k.type ? keyLabel(k) : ""}</td>
                  <td className="mono">{k.fingerprint || k.error}</td>
                  <td>{k.matches ? "yes" : "no"}</td>
                </tr>
              ))}
            </tbody>
          </table>
          {match ? (
            <ConfirmButton
              label={`Pin port ${match.port}`}
              title="Pin Forgejo's SSH host key?"
              sentence={`Baton writes this one key for ${scan.host} port ${match.port} into its known_hosts (replacing any other key for that host and port) and uses ssh://git@${scan.host}:${match.port} for git. Only confirm if the fingerprint below is exactly the one Forgejo shows.`}
              confirmLabel="Pin this key"
              danger={false}
              onConfirm={async () => {
                await api.pinHostKey(scan.host, match.port, fp);
                setScan(null);
                onChanged();
              }}
            >
              <p className="mono confirm__fp" data-testid="confirm-fp">
                {match.fingerprint}
              </p>
            </ConfirmButton>
          ) : (
            <p className="error-note" role="alert">
              No port has that fingerprint. Check the value you pasted; do not pin anything until one matches.
            </p>
          )}
        </div>
      )}
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </div>
  );
}
