package intercept

// Critical-action approval gate (Enhancement 2: Human Approval Gate).
//
// Routine recon (port scans, crawling, passive enumeration) stays automatic.
// State-changing or escalating actions are classified here into a fixed set of
// critical categories. A critical call ALWAYS needs an explicit human Approve
// before it runs:
//
//   - It is evaluated in the agent tool layer (agent.CriticalGate, installed by the
//     server), below every hook, UI and API path, for every agent (planner, worker,
//     main agent, chat), so neither the model nor a direct API call can skip it.
//   - User intercept rules cannot downgrade it: an "allow" rule or the LLM judge
//     never waves a critical call through. A "deny" rule still blocks it outright.
//   - It never times out into "allow". It waits until a reviewer decides or the
//     task is stopped/cancelled, which denies it.
//   - Approval covers exactly one invocation; a retry needs a new approval.

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Category names a critical-action class. Values are stored in the database and
// shown in the UI, so they are stable identifiers.
type Category string

const (
	CatExploitation   Category = "exploitation"
	CatCredentialAtk  Category = "credential_attack"
	CatDestructive    Category = "destructive_write"
	CatScopeExpansion Category = "scope_expansion"
	CatHighVolume     Category = "high_volume"
	CatExfiltration   Category = "data_exfiltration"
	CatPersistence    Category = "persistence"
	CatLateralPrivesc Category = "lateral_privesc"
	CatUnapprovedTool Category = "unapproved_tool"
)

// AllCategories lists every critical category in display order.
var AllCategories = []Category{
	CatExploitation, CatCredentialAtk, CatDestructive, CatScopeExpansion,
	CatHighVolume, CatExfiltration, CatPersistence, CatLateralPrivesc, CatUnapprovedTool,
}

// CategoryLabel returns a short human-readable label for a category.
func CategoryLabel(c Category) string {
	switch c {
	case CatExploitation:
		return "Exploitation"
	case CatCredentialAtk:
		return "Credential attack"
	case CatDestructive:
		return "Destructive / write action"
	case CatScopeExpansion:
		return "Scope expansion"
	case CatHighVolume:
		return "High-volume / load-heavy"
	case CatExfiltration:
		return "Data exfiltration"
	case CatPersistence:
		return "Persistence / backdoor"
	case CatLateralPrivesc:
		return "Lateral movement / privilege escalation"
	case CatUnapprovedTool:
		return "Tool outside the pre-approved toolset"
	}
	return string(c)
}

// Classification is the result of classifying one tool call.
type Classification struct {
	Category Category
	Reason   string // what matched, for the approval card
	Targets  []string
}

type critPattern struct {
	cat    Category
	reason string
	re     *regexp.Regexp
}

// cmdStart anchors a program name at the start of a shell command segment
// (start of text, after a separator, after sudo/env/time wrappers, or as a path).
const cmdStart = `(?:^|["';&|(\x60\n]|\$\(|\bsudo\s+|\bproxychains[0-9]*\s+|\btimeout\s+\d+\s+|/)\s*`

func cmd(names string) string { return cmdStart + `(?:` + names + `)(?:\s|$|;|\|)` }

// critPatterns are evaluated in order; the first match wins. Order puts the
// most severe classes first so a command that matches several gets the most
// specific label.
var critPatterns = []critPattern{
	// --- persistence / backdoor (incl. reverse shells) ---
	{CatPersistence, "reverse shell", regexp.MustCompile(`(?i)(/dev/tcp/|/dev/udp/|\bnc(at)?\b[^\n|;]*\s-[a-z]*e\s|\bmkfifo\b|\bsocat\b[^\n]*\bexec:|\bbash\s+-i\b)`)},
	{CatPersistence, "persistence mechanism", regexp.MustCompile(`(?i)(authorized_keys|\bcrontab\s+(-[a-z]*\s+)*[^-\s]|\bcrontab\s+-e|/etc/cron|\buseradd\b|\badduser\b|\bnet\s+user\s+\S+\s+\S*\s*/add\b|\bschtasks\b[^\n]*/create|\breg(\.exe)?\s+add\b[^\n]*\\run|\bsystemctl\s+enable\b|\bmsfvenom\b|\bweevely\b)`)},
	{CatPersistence, "web shell upload", regexp.MustCompile(`(?i)(<\?php[^\n]*(system|exec|passthru|shell_exec|eval)\s*\(|\b(cmd|shell|backdoor|webshell)\.(php|jsp|jspx|aspx?)\b)`)},

	// --- lateral movement / privilege escalation ---
	{CatLateralPrivesc, "lateral movement / privilege escalation tool", regexp.MustCompile(`(?i)` + cmd(`psexec(\.py)?|wmiexec(\.py)?|smbexec(\.py)?|atexec(\.py)?|dcomexec(\.py)?|evil-winrm|secretsdump(\.py)?|mimikatz|rubeus|impacket-[a-z]+|chisel|ligolo(-ng)?|sshuttle|linpeas(\.sh)?|winpeas(\.exe|\.bat)?|pspy(32|64)?|bloodhound-python|crackmapexec|nxc|netexec`))},
	{CatLateralPrivesc, "SSH tunnel / pivot", regexp.MustCompile(`(?i)\bssh\b[^\n]*\s-[a-zA-Z]*[DLR]\s`)},
	{CatLateralPrivesc, "privilege escalation (sudo/su)", regexp.MustCompile(`(?i)(?:^|[;&|(\n]|\$\()\s*(sudo|su|pkexec|doas)(\s|$)`)},

	// --- credential attacks ---
	{CatCredentialAtk, "credential attack tool", regexp.MustCompile(`(?i)` + cmd(`hydra|medusa|ncrack|patator|kerbrute|john|hashcat|crowbar|spray(ing)?|o365spray|cewl`))},
	{CatCredentialAtk, "password list against a login", regexp.MustCompile(`(?i)(\bwpscan\b[^\n]*(\s-P\s|--passwords)|\bnmap\b[^\n]*--script[= ][^\n]*brute|\b(ffuf|wfuzz)\b[^\n]*(pass(word)?|pwd|rockyou))`)},

	// --- exploitation ---
	{CatExploitation, "exploitation framework", regexp.MustCompile(`(?i)` + cmd(`sqlmap|msfconsole|msfcli|commix|ysoserial|routersploit|rsf\.py|beef-xss|xsser|tplmap|nosqlmap|jexboss|ghauri`))},
	{CatExploitation, "exploit script or module", regexp.MustCompile(`(?i)(\bexploit/[a-z]|\bsearchsploit\b[^\n]*\s-m\s|\bnmap\b[^\n]*--script[= ][^\n]*(exploit|vuln|intrusive|dos)|\bnuclei\b[^\n]*-tags?\s+[^\n]*(rce|exploit|intrusive))`)},

	// --- destructive / write actions against the target ---
	{CatDestructive, "state-changing HTTP method (PUT/PATCH/DELETE)", regexp.MustCompile(`(?i)(\bcurl\b[^\n]*(-X\s*|--request[= ]\s*)["']?(PUT|PATCH|DELETE)\b|\bwget\b[^\n]*--method[= ]["']?(PUT|PATCH|DELETE)\b|\bhttp(ie)?\s+(PUT|PATCH|DELETE)\s|\.(put|patch|delete)\s*\(\s*["']?https?://|method\s*[:=]\s*["'](PUT|PATCH|DELETE)["'])`)},
	{CatDestructive, "data-modifying SQL", regexp.MustCompile(`(?i)\b(DROP\s+(TABLE|DATABASE|SCHEMA|USER)|TRUNCATE\s+TABLE|DELETE\s+FROM\s+\w|UPDATE\s+\w[\w.]*\s+SET\s|INSERT\s+INTO\s+\w|ALTER\s+(TABLE|USER)|GRANT\s+ALL)`)},
	{CatDestructive, "destructive data-store command", regexp.MustCompile(`(?i)\b(FLUSHALL|FLUSHDB|dropDatabase\s*\(|\.drop\s*\(\s*\)|deleteMany\s*\()`)},

	// --- data exfiltration ---
	{CatExfiltration, "upload of local data to a remote host", regexp.MustCompile(`(?i)(\bcurl\b[^\n]*(\s-T\s|--upload-file|-F\s*["']?[\w\[\]-]+=@|--data-binary\s+@|\s-d\s+@|--data(-raw|-urlencode)?\s+@)|\bscp\b[^\n]*\s\S+@?\S*:\S*|\brsync\b[^\n]*\s\S+:\S*|\bnc(at)?\b[^\n]*\s<\s*\S+|\b(aws\s+s3\s+cp|gsutil\s+cp|rclone\s+(copy|sync)|az\s+storage\s+blob\s+upload)\b)`)},
	{CatExfiltration, "known exfiltration / paste endpoint", regexp.MustCompile(`(?i)(webhook\.site|requestbin|pipedream\.net|pastebin\.com|transfer\.sh|file\.io|0x0\.st|ngrok\.io|ngrok-free\.app|burpcollaborator\.net|oastify\.com|interact\.sh|oast\.(pro|live|site|online|fun|me))`)},

	// --- high-volume / load-heavy ---
	{CatHighVolume, "fuzzing / brute-force discovery", regexp.MustCompile(`(?i)` + cmd(`ffuf|gobuster|dirb|dirbuster|dirsearch|feroxbuster|wfuzz|arjun|kiterunner|kr|boofuzz|radamsa`))},
	{CatHighVolume, "mass / aggressive scanning", regexp.MustCompile(`(?i)(` + cmd(`masscan|zmap|rustscan|naabu`) + `|\bnmap\b[^\n]*(-T\s*5|--min-rate|-sU\b[^\n]*-p-|--max-parallelism))`)},
	{CatHighVolume, "load / stress testing", regexp.MustCompile(`(?i)` + cmd(`ab|wrk|siege|hping3|slowloris|slowhttptest|vegeta|locust|hey|bombardier|t50|goldeneye|thc-ssl-dos`))},
}

// shellTools carry a shell command in their input.
var shellTools = map[string]string{
	"Bash":       "command",
	"shell_open": "command",
	"shell_send": "text",
	"Monitor":    "command",
}

// scopeTools widen the engagement's authorized asset scope.
var scopeTools = map[string]bool{
	"add_task_scope":    true,
	"add_company_scope": true,
}

// ClassifyCritical decides whether a tool call is a critical action. outsideToolset
// is true when the tool is not part of the platform's pre-approved built-in toolset
// (MCP servers, custom tools, ...). It returns ok=false for routine actions.
func ClassifyCritical(tool string, input []byte, outsideToolset bool) (Classification, bool) {
	if scopeTools[tool] {
		return Classification{Category: CatScopeExpansion, Reason: "agent requests to add assets to the authorized scope (" + tool + ")", Targets: ExtractTargets(string(input))}, true
	}
	subject := ""
	if field, ok := shellTools[tool]; ok {
		subject = jsonStringField(input, field)
	} else if tool == "WebFetch" || strings.HasPrefix(tool, "mcp__") || outsideToolset {
		subject = string(input)
	}
	if subject != "" {
		for _, p := range critPatterns {
			if p.re.MatchString(subject) {
				return Classification{Category: p.cat, Reason: p.reason, Targets: ExtractTargets(subject)}, true
			}
		}
	}
	if outsideToolset {
		return Classification{Category: CatUnapprovedTool, Reason: "tool " + tool + " is not in the pre-approved toolset", Targets: ExtractTargets(string(input))}, true
	}
	return Classification{}, false
}

var (
	reURLHost = regexp.MustCompile(`(?i)\b(?:https?|ftp|wss?)://([a-z0-9._\-\[\]:]+)`)
	reIPv4    = regexp.MustCompile(`\b(?:25[0-5]|2[0-4]\d|1?\d?\d)(?:\.(?:25[0-5]|2[0-4]\d|1?\d?\d)){3}(?:/\d{1,2})?\b`)
	reDomain  = regexp.MustCompile(`(?i)\b(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+(?:[a-z]{2,24})\b`)
	// File-name-like tokens the domain regex would otherwise pick up.
	reFileExt = regexp.MustCompile(`(?i)\.(txt|json|xml|php|jsp|jspx|aspx?|html?|js|py|sh|rb|pl|go|lst|log|csv|yaml|yml|conf|cfg|ini|bak|zip|tar|gz|exe|bat|ps1|md|db|sql)$`)
)

// ExtractTargets returns up to five distinct hosts, IPs or URLs that the text
// refers to, so the approval card can show which asset the action is against.
func ExtractTargets(text string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.TrimRight(strings.ToLower(strings.TrimSpace(s)), ".:")
		if s == "" || seen[s] || len(out) >= 5 {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, m := range reURLHost.FindAllStringSubmatch(text, -1) {
		h := m[1]
		if i := strings.LastIndex(h, ":"); i > 0 && !strings.HasSuffix(h, "]") {
			h = h[:i]
		}
		add(h)
	}
	for _, m := range reIPv4.FindAllString(text, -1) {
		add(m)
	}
	for _, m := range reDomain.FindAllString(text, -1) {
		if reFileExt.MatchString(m) {
			continue
		}
		add(m)
	}
	return out
}

func jsonStringField(input []byte, field string) string {
	m := map[string]any{}
	if err := json.Unmarshal(input, &m); err != nil {
		return string(input)
	}
	if s, ok := m[field].(string); ok {
		return s
	}
	return string(input)
}
