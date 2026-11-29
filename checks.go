package java

import (
	"regexp"
	"strconv"
	"strings"

	ts "github.com/odvcencio/gotreesitter"
)

// Issue is something a check found, with what to do about it.
type Issue struct {
	Rule       string
	Severity   string // critical, high, medium, low, info
	Title      string
	Detail     string
	Suggestion string
	Line, End  int
}

// Check runs every check on a parsed file and returns what it finds. lines limits results to
// those lines (the lines a commit changed); nil means the whole file.
func Check(f *File, lines map[int]bool) []Issue { return CheckWith(f, lines, nil) }

// Facts is what the checks know about the whole project beyond the file they read. Nil means nothing.
type Facts struct {
	// Optional names the project's methods that return an Optional, wherever they are declared. A name some
	// other project method declares with another return type is left out, so a call to it is never guessed.
	Optional map[string]bool
	Habits   *Habits // the project's own habits; code that breaks a strong one is reported
	// Served maps each service of the repository (the folder holding its src/main/java) to the routes its
	// controllers serve, so a Feign client's calls can be checked against the other side.
	Served map[string][]Endpoint
	// Sentinels names the constants, as Owner.NAME, that some file passes around as a value, such as
	// put(loc, Connector.ALLOW_NEITHER): markers the code compares by identity on purpose.
	Sentinels map[string]bool
}

// FactsOf gathers Facts from parsed files, usually every main Java file of the project.
func FactsOf(files []*File) *Facts {
	returns := map[string]bool{}
	for _, f := range files {
		for _, t := range f.Types {
			for _, m := range t.Methods {
				opt := strings.HasPrefix(simpleTypeRaw(m.Returns), "Optional")
				if seen, ok := returns[m.Name]; ok {
					opt = opt && seen
				}
				returns[m.Name] = opt
			}
		}
	}
	facts := &Facts{Optional: map[string]bool{}, Habits: MineHabits(files), Served: servedBy(files), Sentinels: sentinelsIn(files)}
	for name, opt := range returns {
		if opt {
			facts.Optional[name] = true
		}
	}
	return facts
}

// CheckWith runs the checks on a file, using facts about the rest of the project when given.
func CheckWith(f *File, lines map[int]bool, facts *Facts) []Issue {
	if f.Root == nil {
		return nil
	}
	if facts == nil {
		facts = &Facts{}
	}
	c := &checker{f: f, lines: lines, test: strings.Contains("/"+f.Path, "/src/test/"), facts: facts}
	c.walk(f.Root, scope{})
	c.habitIssues(facts.Habits)
	for _, t := range f.Types {
		c.typeChecks(t)
		if !c.test {
			c.unservedCalls(t)
		}
	}
	return c.out
}

type checker struct {
	f     *File
	lines map[int]bool
	test  bool
	facts *Facts
	out   []Issue
}

// scope maps names visible in a method to their declared types.
type scope map[string]string

func (c *checker) add(n *ts.Node, rule, severity, title, detail, suggestion string) {
	start, end := line(n), endLine(n)
	if c.lines != nil {
		hit := false
		for l := start; l <= end; l++ {
			hit = hit || c.lines[l]
		}
		if !hit {
			return
		}
	}
	for _, o := range c.out { // one finding per rule per line
		if o.Rule == rule && o.Line == start {
			return
		}
	}
	c.out = append(c.out, Issue{Rule: rule, Severity: severity, Title: title, Detail: detail, Suggestion: suggestion, Line: start, End: end})
}

var (
	secretName = regexp.MustCompile(`(?i)(password|passwd|secret|api_?key|token|credential)s?$`)
	sqlMethods = map[string]bool{"createQuery": true, "createNativeQuery": true, "query": true, "queryForObject": true, "queryForList": true, "update": true, "execute": true, "executeQuery": true, "executeUpdate": true, "prepareStatement": true,
		"sql": true, "queryForMap": true, "queryForRowSet": true, "queryForStream": true, "batchUpdate": true, "addBatch": true, "prepareCall": true} // sql: Spring's JdbcClient and R2DBC's DatabaseClient
	queryMethods = map[string]bool{"query": true, "queryForObject": true, "queryForList": true, "queryForMap": true, "queryForRowSet": true, "queryForStream": true}
	writeStmt    = regexp.MustCompile(`(?is)^\s*(update|insert|delete|merge)\b`)
	returnsRows  = regexp.MustCompile(`(?i)\b(returning|output)\b`)
	constantName = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	boxedTypes   = map[string]bool{"Long": true, "Integer": true, "Short": true, "Byte": true, "Double": true, "Float": true, "Character": true, "Boolean": true, "BigDecimal": true}
	numberLit    = regexp.MustCompile(`^-?[0-9][0-9_]*(\.[0-9_]+)?[dDfF]?$`)
	wholeNumber  = regexp.MustCompile(`^-?[0-9][0-9_]*[lL]?$`)
)

func (c *checker) walk(n *ts.Node, sc scope) {
	switch n.Type(lang) {
	case "class_body", "enum_body", "interface_body":
		sc = scope{}
		for _, m := range named(n) {
			if m.Type(lang) == "field_declaration" {
				c.declare(m, sc)
			}
		}
	case "method_declaration", "constructor_declaration", "lambda_expression":
		inner := scope{}
		for k, v := range sc {
			inner[k] = v
		}
		if ps := field(n, "parameters"); ps != nil {
			for _, p := range named(ps) {
				if t := field(p, "type"); t != nil {
					inner[c.f.text(field(p, "name"))] = c.f.text(t)
				}
			}
		}
		sc = inner
		if n.Type(lang) != "lambda_expression" {
			c.methodChecks(n)
		}
	case "local_variable_declaration":
		c.declare(n, sc)
	case "catch_clause":
		c.emptyCatch(n)
	case "method_invocation":
		c.call(n, sc)
	case "binary_expression":
		c.equality(n, sc)
	case "object_creation_expression":
		c.creation(n, sc)
	case "variable_declarator":
		c.secret(n)
	}
	for _, k := range named(n) {
		c.walk(k, sc)
	}
}

func (c *checker) declare(n *ts.Node, sc scope) {
	typ := c.f.text(field(n, "type"))
	for _, d := range named(n) {
		if d.Type(lang) == "variable_declarator" {
			sc[c.f.text(field(d, "name"))] = typ
		}
	}
}

func (c *checker) emptyCatch(n *ts.Node) {
	body := field(n, "body")
	if body == nil || body.NamedChildCount() > 0 {
		return
	}
	// A comment in the block says the developer meant it.
	if strings.Contains(c.f.text(body), "//") || strings.Contains(c.f.text(body), "/*") {
		return
	}
	c.add(n, "empty-catch", "medium", "Exception swallowed by an empty catch block",
		"The error disappears: the caller carries on as if it worked, and nothing is logged to find it later.",
		"Log it with context, rethrow it wrapped, or handle it. If ignoring it is right, say why in a comment.")
}

func (c *checker) call(n *ts.Node, sc scope) {
	name := c.f.text(field(n, "name"))
	obj := c.f.text(field(n, "object"))
	args := field(n, "arguments")
	switch {
	case name == "printStackTrace" && (args == nil || args.NamedChildCount() == 0) && !c.test:
		c.add(n, "print-stack-trace", "low", "printStackTrace() instead of the logger",
			"It writes to standard error with no level, time or request context, so it is lost in production logs.",
			`log.error("What failed and for which input", e);`)
	case (obj == "System.out" || obj == "System.err") && strings.HasPrefix(name, "print") && !c.test && !c.reportsError(n, obj):
		c.add(n, "system-out", "low", "Printing to the console instead of logging",
			"Console output has no level and cannot be turned off or searched like log lines.",
			"Use the class's logger.")
	case name == "setIfAbsent" && args != nil && args.NamedChildCount() == 2 && strings.Contains(obj, "opsForValue") && c.lockContext(n, args):
		c.add(n, "lock-without-expiry", "high", "A Redis lock set with no expiry",
			"setIfAbsent(key, value) without a timeout keeps the key until something deletes it. If the holder crashes or "+
				"is stopped before it releases the lock, the key stays for good and every later run finds it taken.",
			"Give it a timeout longer than the work it guards: setIfAbsent(key, owner, Duration.ofMinutes(30)).")
	case name == "get" && (args == nil || args.NamedChildCount() == 0) && c.optional(field(n, "object"), sc):
		if method := enclosing(n, "method_declaration"); method == nil || !regexp.MustCompile(`\.(isPresent|isEmpty|ifPresent)\(`).MatchString(c.f.text(method)) {
			c.add(n, "optional-get", "high", "Optional.get() without checking it has a value",
				"When nothing is found this throws NoSuchElementException, which reaches users as a 500 error instead of a clear 404 or 400.",
				`.orElseThrow(() -> new NotFoundException("No order " + id))`)
		}
	case obj == "UUID" && name == "randomUUID" && c.inRetryLoop(n):
		c.add(n, "retry-new-id", "high", "A new random id on every retry",
			"Each attempt sends a different id, so the other side cannot tell a retry from a new request. If an earlier attempt "+
				"went through before timing out, the work is done twice, such as a second charge.",
			"Make the id once, before the loop, and send the same one on every attempt.")
	case name == "skip" && args != nil && args.NamedChildCount() == 1 && regexp.MustCompile(`^(java\.lang\.)?(Exception|Throwable|RuntimeException)\.class$`).MatchString(c.f.text(args.NamedChild(0))),
		name == "skipLimit" && args != nil && args.NamedChildCount() == 1 && c.f.text(args.NamedChild(0)) == "Integer.MAX_VALUE":
		c.add(n, "batch-skip-all", "high", "Batch step skips every failure",
			"Any error on any item is skipped and the step still finishes as COMPLETED, so items are lost without the run failing "+
				"or anyone being told.",
			"Skip only the specific exceptions you expect, with a small skipLimit, and record skipped items with a SkipListener.")
	case obj == "Duration" && (name == "ofMillis" || name == "ofSeconds") && args != nil && args.NamedChildCount() == 1:
		c.durationUnit(n, name, args.NamedChild(0))
	case queryMethods[name] && c.writeSQL(n, name, args):
		c.add(n, "write-as-query", "high", "A statement that changes rows, run as a query",
			name+"() expects the statement to return rows. An UPDATE, INSERT or DELETE without RETURNING returns none, so "+
				"the database driver throws an error and the call fails every time it runs.",
			"Run it with update(), which returns how many rows changed: .update() == 1.")
	case sqlMethods[name] && args != nil && args.NamedChildCount() > 0:
		if first := args.NamedChild(0); first.Type(lang) == "binary_expression" && strings.Contains(c.f.text(first), "+") && strings.Contains(c.f.text(first), `"`) {
			if !allLiterals(c.f, first) {
				c.add(n, "sql-concatenation", "critical", "SQL built by joining strings",
					"Values joined into the query text can change the query itself: SQL injection. They also stop the database reusing the query plan.",
					"Use a parameter: `where id = :id` with setParameter, or `?` with arguments.")
			}
		}
	}
}

// optional says whether an expression is an Optional: a variable declared as one, or a call to a
// find... method, which Spring Data repositories return as Optional.
func (c *checker) optional(n *ts.Node, sc scope) bool {
	if n == nil {
		return false
	}
	switch n.Type(lang) {
	case "identifier":
		return strings.HasPrefix(simpleTypeRaw(sc[c.f.text(n)]), "Optional")
	case "method_invocation":
		name := c.f.text(field(n, "name"))
		return strings.HasPrefix(name, "findBy") || name == "findById" || name == "findFirst" || name == "findAny" || c.facts.Optional[name]
	}
	return false
}

func simpleTypeRaw(t string) string {
	if i := strings.LastIndex(t, "."); i >= 0 && !strings.Contains(t[:i], "<") {
		t = t[i+1:]
	}
	return strings.TrimSpace(t)
}

// allLiterals says the text is fixed: string literals and constants named in capitals, such as SELECT, joined.
func allLiterals(f *File, n *ts.Node) bool {
	if n.Type(lang) == "string_literal" || n.Type(lang) == "identifier" && constantName.MatchString(f.text(n)) {
		return true
	}
	if n.Type(lang) == "parenthesized_expression" && n.NamedChildCount() == 1 {
		return allLiterals(f, n.NamedChild(0))
	}
	if n.Type(lang) != "binary_expression" {
		return false
	}
	for _, k := range named(n) {
		if !allLiterals(f, k) {
			return false
		}
	}
	return true
}

func enclosing(n *ts.Node, kind string) *ts.Node {
	for p := n.Parent(); p != nil; p = p.Parent() {
		if p.Type(lang) == kind {
			return p
		}
	}
	return nil
}

// equality finds == and != between objects, which compares identity rather than value.
func (c *checker) equality(n *ts.Node, sc scope) {
	op := c.f.text(field(n, "operator"))
	if op != "==" && op != "!=" {
		return
	}
	left, right := field(n, "left"), field(n, "right")
	if left == nil || right == nil || c.f.text(left) == "null" || c.f.text(right) == "null" {
		return
	}
	isString := func(x *ts.Node) bool {
		return x.Type(lang) == "string_literal" || x.Type(lang) == "identifier" && simpleTypeRaw(sc[c.f.text(x)]) == "String"
	}
	isBoxed := func(x *ts.Node) bool {
		return x.Type(lang) == "identifier" && boxedTypes[simpleTypeRaw(sc[c.f.text(x)])]
	}
	// Anything compared with == against a known String is compared by identity, unless it is a
	// primitive literal, which would not compile anyway.
	plain := func(x *ts.Node) bool {
		k := x.Type(lang)
		return k == "character_literal" || k == "decimal_integer_literal" || k == "true" || k == "false"
	}
	if c.sentinelRef(left) || c.sentinelRef(right) || c.unchanged(n, left, right) || c.unchanged(n, right, left) || c.fastPath(n) {
		return // identity is what is meant
	}
	switch {
	case isString(left) && !plain(right) || isString(right) && !plain(left):
		c.add(n, "string-identity", "high", "Strings compared with "+op,
			op+" checks whether both are the same object, not the same text. Equal strings from a request or the database are usually different objects, so this is false when it should be true.",
			"Use a.equals(b), or Objects.equals(a, b) when either can be null.")
	case isBoxed(left) && isBoxed(right):
		c.add(n, "boxed-identity", "high", "Boxed numbers compared with "+op,
			op+" on Long or Integer compares objects. It works for small values from a cache, so tests pass, then fails for larger ids.",
			"Use Objects.equals(a, b), or compare primitive values.")
	}
}

func (c *checker) creation(n *ts.Node, sc scope) {
	typ := c.f.text(field(n, "type"))
	args := field(n, "arguments")
	if typ == "BigDecimal" && args != nil && args.NamedChildCount() == 1 {
		a := args.NamedChild(0)
		text := c.f.text(a)
		if c.isDouble(a, sc) || numberLit.MatchString(text) && !wholeNumber.MatchString(text) {
			c.add(n, "bigdecimal-double", "medium", "BigDecimal made from a double",
				"new BigDecimal(0.1) is 0.1000000000000000055511151231257827: the double's binary error is kept. Money totals drift and equality checks fail.",
				`new BigDecimal("0.1") or BigDecimal.valueOf(0.1)`)
		}
	}
}

// isDouble says an expression works out to a double or float: a floating literal or variable, a cast to one, a Math
// function that returns one, or arithmetic with any of these, such as 1 + percent / 100 with a double percent.
func (c *checker) isDouble(n *ts.Node, sc scope) bool {
	switch n.Type(lang) {
	case "decimal_floating_point_literal":
		return true
	case "identifier":
		t := simpleTypeRaw(sc[c.f.text(n)])
		return t == "double" || t == "float" || t == "Double" || t == "Float"
	case "cast_expression":
		t := c.f.text(field(n, "type"))
		return t == "double" || t == "float"
	case "parenthesized_expression":
		return n.NamedChildCount() == 1 && c.isDouble(n.NamedChild(0), sc)
	case "method_invocation":
		name := c.f.text(field(n, "name"))
		return c.f.text(field(n, "object")) == "Math" && (name == "pow" || name == "sqrt" || name == "random" || name == "exp" || name == "log")
	case "binary_expression":
		switch c.f.text(field(n, "operator")) {
		case "+", "-", "*", "/", "%":
			return c.isDouble(field(n, "left"), sc) || c.isDouble(field(n, "right"), sc)
		}
	}
	return false
}

func (c *checker) secret(n *ts.Node) {
	name := c.f.text(field(n, "name"))
	v := field(n, "value")
	if v == nil || v.Type(lang) != "string_literal" || c.test || !secretName.MatchString(name) {
		return
	}
	if text := strings.Trim(c.f.text(v), `"`); len(text) >= 4 && !strings.HasPrefix(text, "${") {
		c.add(n, "hardcoded-secret", "high", "A secret written in the code",
			"Anyone who can read the repository, its history or a built jar can read it, and changing it needs a release.",
			"Read it from configuration or a secret store: @Value(\"${payment.api-key}\").")
	}
}

func (c *checker) methodChecks(n *ts.Node) {
	mods := ""
	for _, k := range named(n) {
		if k.Type(lang) == "modifiers" {
			mods = c.f.text(k)
		}
	}
	c.unusedPathVariable(n)
	if strings.Contains(mods, "@Transactional") && regexp.MustCompile(`\bprivate\b`).MatchString(mods) {
		c.add(n, "transactional-private", "high", "@Transactional on a private method does nothing",
			"Spring applies transactions through a proxy, which only sees public methods called from another bean. The code runs without a transaction.",
			"Make the method public and call it from another bean, or put @Transactional on the public caller.")
	}
	if strings.Contains(mods, "@Transactional") && n.Type(lang) == "method_declaration" {
		if body := field(n, "body"); body != nil && regexp.MustCompile(`catch\s*\(\s*(Exception|RuntimeException|Throwable)\b`).MatchString(c.f.text(body)) &&
			!regexp.MustCompile(`\bthrow\b`).MatchString(c.f.text(body)) {
			c.add(n, "transaction-swallowed", "high", "@Transactional method catches the error and carries on",
				"Catching the exception stops the rollback, so half the work is committed.",
				"Rethrow after logging, or call TransactionAspectSupport.currentTransactionStatus().setRollbackOnly().")
		}
	}
}

func (c *checker) typeChecks(t Type) {
	if c.test {
		return
	}
	var equals, hash *Method
	for i := range t.Methods {
		m := &t.Methods[i]
		switch {
		case m.Name == "equals" && len(m.Params) == 1:
			equals = m
		case m.Name == "hashCode" && len(m.Params) == 0:
			hash = m
		}
		if m.Cost.LoopIO > 0 {
			from, to := m.Cost.LoopFrom, m.Cost.LoopTo
			if from == 0 {
				from, to = m.Line, m.End
			}
			c.addAt(from, to, "slow-call-in-loop", "medium", "Database or remote call repeated in a loop",
				"Each pass makes a round trip, so time grows with the data: the N+1 problem. It is fast with test data and slow in production.",
				"Load everything in one query (findAllById, a join or an IN clause) or one batched call, then loop in memory.")
		}
		if m.Cost.Complexity > 15 {
			c.addAt(m.Line, m.End, "complex-method", "low", m.Name+"() has "+itoa(m.Cost.Complexity)+" paths",
				"Each path needs its own test, and changes in one branch easily break another.",
				"Split it into smaller methods, each with one job.")
		}
	}
	if equals != nil && hash == nil && t.Kind == "class" {
		c.addAt(equals.Line, equals.End, "equals-without-hashcode", "medium", "equals() without hashCode()",
			"Equal objects get different hash codes, so HashMap and HashSet treat them as different: lookups miss and sets hold duplicates.",
			"Add hashCode() using the same fields: Objects.hash(a, b).")
	}
	for _, f := range t.Fields {
		if strings.Contains(f.Type, "SimpleDateFormat") && !strings.Contains(f.Type, "ThreadLocal") && !c.guarded(f.Name) {
			if decl := c.fieldDeclaration(f.Line); strings.Contains(decl, "static") {
				c.addAt(f.Line, f.Line, "shared-date-format", "high", "Shared SimpleDateFormat is not thread-safe",
					"Concurrent requests corrupt its internal state and produce wrong dates or exceptions, only under load.",
					"Use java.time.format.DateTimeFormatter, which is immutable and safe to share.")
			}
		}
	}
}

func (c *checker) fieldDeclaration(line int) string {
	if line < 1 || line > len(c.f.Lines) {
		return ""
	}
	return c.f.Lines[line-1]
}

// addAt is add for findings known by line numbers rather than a node.
func (c *checker) addAt(start, end int, rule, severity, title, detail, suggestion string) {
	if c.lines != nil {
		hit := false
		for l := start; l <= end; l++ {
			hit = hit || c.lines[l]
		}
		if !hit {
			return
		}
	}
	c.out = append(c.out, Issue{Rule: rule, Severity: severity, Title: title, Detail: detail, Suggestion: suggestion, Line: start, End: end})
}

// durationUnit finds a time written in one unit and passed as another: Duration.ofMillis(24 * 60 * 60) is 86.4
// seconds, not a day, and Duration.ofSeconds(3_600_000) is 41 days, not an hour.
func (c *checker) durationUnit(n *ts.Node, name string, arg *ts.Node) {
	v, ok := constant(c.f, arg)
	if !ok || v <= 0 {
		return
	}
	switch {
	case name == "ofMillis" && v%3600 == 0 && v%1000 != 0:
		c.add(n, "duration-unit", "high", "Seconds passed as milliseconds",
			"Duration.ofMillis("+c.f.text(arg)+") is "+itoa(int(v/1000))+"."+itoa(int(v%1000/100))+" seconds. The number is a whole count of hours in seconds, so it was most likely meant as seconds.",
			"Duration.ofSeconds("+c.f.text(arg)+"), or better Duration.ofHours(...) / ofMinutes(...).")
	case name == "ofSeconds" && v%3_600_000 == 0:
		c.add(n, "duration-unit", "high", "Milliseconds passed as seconds",
			"Duration.ofSeconds("+c.f.text(arg)+") is "+itoa(int(v/86400))+" days. The number is a whole count of hours in milliseconds, so it was most likely meant as milliseconds.",
			"Duration.ofMillis("+c.f.text(arg)+"), or better Duration.ofHours(...) / ofMinutes(...).")
	}
}

// constant works out a whole-number expression made only of literals and *, such as 24 * 60 * 60.
func constant(f *File, n *ts.Node) (int64, bool) {
	switch n.Type(lang) {
	case "decimal_integer_literal":
		v, err := strconv.ParseInt(strings.TrimRight(strings.ReplaceAll(f.text(n), "_", ""), "lL"), 10, 64)
		return v, err == nil
	case "parenthesized_expression":
		if n.NamedChildCount() == 1 {
			return constant(f, n.NamedChild(0))
		}
	case "binary_expression":
		if op := field(n, "operator"); op != nil && f.text(op) == "*" {
			a, ok1 := constant(f, field(n, "left"))
			b, ok2 := constant(f, field(n, "right"))
			return a * b, ok1 && ok2
		}
	}
	return 0, false
}

// unusedPathVariable finds a value the URL names that the method never reads, such as a customerId in
// /customers/{customerId}/orders/{orderId}: the request is served whatever it says, so when it names an owner, any
// caller can reach another owner's data.
func (c *checker) unusedPathVariable(n *ts.Node) {
	ps, body := field(n, "parameters"), field(n, "body")
	if ps == nil || body == nil {
		return
	}
	text := c.f.text(body)
	head := c.f.text(n)[:int(ps.StartByte())-int(n.StartByte())] // annotations, modifiers and name
	for _, p := range named(ps) {
		if p.Type(lang) != "formal_parameter" || !strings.Contains(c.f.text(p), "@PathVariable") {
			continue
		}
		name := c.f.text(field(p, "name"))
		if name == "" || regexp.MustCompile(`\b`+regexp.QuoteMeta(name)+`\b`).MatchString(text) {
			continue
		}
		if regexp.MustCompile(`#` + regexp.QuoteMeta(name) + `\b`).MatchString(head) {
			continue // a security annotation such as @PreAuthorize("...(#appId)") reads it
		}
		c.add(n, "unused-path-variable", "high", "The URL's "+name+" is never used",
			"The request is served whatever "+name+" says. When it names an owner, such as a customer or account, any caller "+
				"can read or change another owner's data by changing the other id in the URL.",
			"Check that the record belongs to "+name+", for example .filter(o -> o.customerId() == "+name+"), and answer 404 when it does not.")
	}
}

// inRetryLoop says n is inside a loop that catches errors and goes round again: a retry.
func (c *checker) inRetryLoop(n *ts.Node) bool {
	for p := n.Parent(); p != nil; p = p.Parent() {
		switch p.Type(lang) {
		case "method_declaration", "lambda_expression", "class_body":
			return false
		case "for_statement", "while_statement", "do_statement", "enhanced_for_statement":
			return strings.Contains(c.f.text(p), "catch")
		}
	}
	return false
}

// hasLogger says the file has a logger to use instead of the console.
var hasLogger = regexp.MustCompile(`\b(Logger|LoggerFactory|LogManager|Log)\b|@Slf4j|@Log4j2?\b|@CommonsLog|java\.util\.logging`)

// reportsError says a print is a program telling its user about an error it caught, in a file with no logger: the
// one way such a program has to say it. maze-lab's "Say when the high score cannot be saved" printed to System.err
// in a catch that had been empty, and was flagged; a System.out trace left in drawing code is still reported.
func (c *checker) reportsError(n *ts.Node, obj string) bool {
	return obj == "System.err" && enclosing(n, "catch_clause") != nil && !hasLogger.Match(c.f.Src)
}

// lockContext says a call is taking a lock: the class, the method or the key it sets is named for one. A value set
// once with setIfAbsent for another reason (a first-seen marker) may mean to last for ever.
func (c *checker) lockContext(n *ts.Node, args *ts.Node) bool {
	lock := func(s string) bool { return strings.Contains(strings.ToLower(s), "lock") }
	if lock(c.f.text(args.NamedChild(0))) {
		return true
	}
	if m := enclosing(n, "method_declaration"); m != nil && lock(c.f.text(field(m, "name"))) {
		return true
	}
	for t := n.Parent(); t != nil; t = t.Parent() {
		if k := t.Type(lang); k == "class_declaration" || k == "record_declaration" || k == "interface_declaration" {
			return lock(c.f.text(field(t, "name")))
		}
	}
	return false
}

// writeSQL says whether a query call runs a statement that changes rows and returns none: the SQL is a string
// literal, given to Spring's JdbcClient .sql(...) earlier in the chain, or to JdbcTemplate as the first argument.
func (c *checker) writeSQL(n *ts.Node, name string, args *ts.Node) bool {
	var lit *ts.Node
	if args != nil && args.NamedChildCount() > 0 && name != "query" || args != nil && args.NamedChildCount() > 1 {
		lit = args.NamedChild(0) // jdbcTemplate.query("UPDATE ...", mapper)
	}
	for o := field(n, "object"); lit == nil && o != nil && o.Type(lang) == "method_invocation"; o = field(o, "object") {
		if c.f.text(field(o, "name")) == "sql" {
			if a := field(o, "arguments"); a != nil && a.NamedChildCount() == 1 {
				lit = a.NamedChild(0)
			}
			break
		}
	}
	if lit == nil || lit.Type(lang) != "string_literal" {
		return false
	}
	text := strings.Trim(c.f.text(lit), `"`)
	return writeStmt.MatchString(text) && !returnsRows.MatchString(text)
}

// sentinelRef says x names a constant that the project passes around as a value: an argument, an assignment, a
// return value or an array element, such as matches(ANY_VALUE), values[i] = NULL_SENTINEL or, in another file,
// put(loc, Connector.ALLOW_NEITHER). Code that does this compares with the constant by identity on purpose, as a
// marker. A constant that is only ever compared, such as HR in role != HR, is still checked.
func (c *checker) sentinelRef(x *ts.Node) bool {
	name, owner := c.f.text(x), ""
	switch x.Type(lang) {
	case "field_access":
		name = c.f.text(field(x, "field"))
		owner = c.f.text(field(x, "object"))
		if i := strings.LastIndex(owner, "."); i >= 0 {
			owner = owner[i+1:]
		}
	case "identifier":
		for _, t := range c.f.Types {
			for _, fl := range t.Fields {
				if fl.Name == name {
					owner = t.Name
				}
			}
		}
	default:
		return false
	}
	if len(name) < 2 || !constantName.MatchString(name) {
		return false
	}
	if owner != "" && c.facts.Sentinels[owner+"."+name] {
		return true
	}
	src := string(c.f.Src)
	for _, at := range regexp.MustCompile(`\b`+regexp.QuoteMeta(name)+`\b`).FindAllStringIndex(src, -1) {
		if valueUse(src, at[0], at[1]) {
			return true
		}
	}
	return false
}

var qualifiedConstant = regexp.MustCompile(`\b([A-Z][A-Za-z0-9_$]*)\s*\.\s*([A-Z][A-Z0-9_]+)\b`)

// sentinelsIn finds the constants the files pass around as values by their qualified name, Owner.NAME.
func sentinelsIn(files []*File) map[string]bool {
	out := map[string]bool{}
	for _, f := range files {
		src := string(f.Src)
		for _, m := range qualifiedConstant.FindAllStringSubmatchIndex(src, -1) {
			if valueUse(src, m[0], m[1]) {
				out[src[m[2]:m[3]]+"."+src[m[4]:m[5]]] = true
			}
		}
	}
	return out
}

// valueUse says the name at src[start:end] is used as a value: given as an argument or array element, assigned,
// returned or chosen in a ?: expression. Compared, declared, called on or a case label is not.
func valueUse(src string, start, end int) bool {
	before := strings.TrimRight(src[:start], " \t\r\n")
	for strings.HasSuffix(before, ".") { // Owner.NAME: look before the owner
		before = strings.TrimRight(strings.TrimRightFunc(before[:len(before)-1], func(r rune) bool {
			return r == '_' || r == '$' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
		}), " \t\r\n")
	}
	after := strings.TrimLeft(src[end:], " \t\r\n")
	switch {
	case strings.HasPrefix(after, "==") || strings.HasPrefix(after, "!=") || strings.HasPrefix(after, ".") ||
		strings.HasPrefix(after, "=") || strings.HasSuffix(before, "==") || strings.HasSuffix(before, "!=") ||
		strings.HasSuffix(before, "<=") || strings.HasSuffix(before, ">="):
		return false
	case strings.HasSuffix(before, "(") || strings.HasSuffix(before, ",") || strings.HasSuffix(before, "=") ||
		strings.HasSuffix(before, "{") || strings.HasSuffix(before, "?") || strings.HasSuffix(before, "->") ||
		strings.HasSuffix(before, "return") || strings.HasSuffix(before, ":") && !regexp.MustCompile(`\bcase$`).MatchString(before):
		return true
	}
	return false
}

// unchanged says v is a local variable set from a call that was given other, and the comparison asks whether that
// call returned the very same object, as in String t = truncate(s, n); if (t == s): nothing changed.
func (c *checker) unchanged(n, v, other *ts.Node) bool {
	if v.Type(lang) != "identifier" {
		return false
	}
	method := enclosing(n, "method_declaration")
	if method == nil {
		method = enclosing(n, "constructor_declaration")
	}
	if method == nil {
		return false
	}
	text, at := c.f.text(method), int(n.StartByte())-int(method.StartByte())
	var last []string // the assignment nearest before the comparison
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(c.f.text(v)) + `\s*=\s*[\w.<>]+\(([^;]*)\);`)
	for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
		if m[1] <= at {
			last = []string{text[m[2]:m[3]]}
		}
	}
	return last != nil && strings.Contains(last[0], c.f.text(other))
}

// fastPath says the comparison is if (a == b) return true;, the usual shortcut before comparing contents, which is
// right whatever a and b are.
func (c *checker) fastPath(n *ts.Node) bool {
	if c.f.text(field(n, "operator")) != "==" {
		return false
	}
	p := n.Parent()
	if p != nil && p.Type(lang) == "parenthesized_expression" {
		p = p.Parent()
	}
	if p == nil || p.Type(lang) != "if_statement" {
		return false
	}
	body := strings.Join(strings.Fields(c.f.text(field(p, "consequence"))), "")
	return body == "returntrue;" || body == "{returntrue;}"
}

// guarded says every use of a shared field is inside a synchronized (name) block, so one thread at a time uses it.
func (c *checker) guarded(name string) bool {
	src := string(c.f.Src)
	uses := regexp.MustCompile(`\b`+regexp.QuoteMeta(name)+`\s*\.`).FindAllStringIndex(src, -1)
	if len(uses) == 0 {
		return false
	}
	locks := regexp.MustCompile(`synchronized\s*\(\s*(this\.)?`+regexp.QuoteMeta(name)+`\s*\)\s*\{`).FindAllStringIndex(src, -1)
	for _, u := range uses {
		inside := false
		for _, l := range locks {
			if end := blockEnd(src, l[1]-1); l[1] <= u[0] && u[0] < end {
				inside = true
			}
		}
		if !inside {
			return false
		}
	}
	return true
}

// blockEnd is the position of the brace that closes the one at open.
func blockEnd(src string, open int) int {
	depth := 0
	for i := open; i < len(src); i++ {
		switch src[i] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return len(src)
}
