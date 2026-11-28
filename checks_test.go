package java

import (
	"sort"
	"strings"
	"testing"
)

// Each case is a snippet with the rules it must raise. The "clean" cases must raise nothing.
var checkCases = []struct {
	name, src string
	want      []string
}{
	{"empty catch", `class A { void a() { try { x(); } catch (Exception e) { } } }`, []string{"empty-catch"}},
	{"catch with a reason", `class A { void a() { try { x(); } catch (Exception e) { // not needed here
	} } }`, nil},
	{"printStackTrace", `class A { void a() { try { x(); } catch (Exception e) { e.printStackTrace(); } } }`, []string{"print-stack-trace"}},
	{"console", `class A { void a() { System.out.println("hi"); } }`, []string{"system-out"}},
	// shop-lab "Hold the settlement lock until the run finishes": the timeout was taken away.
	{"lock with no expiry", `class SettlementLock { boolean acquire(String owner) { return Boolean.TRUE.equals(redis.opsForValue().setIfAbsent(KEY, owner)); } }`, []string{"lock-without-expiry"}},
	{"lock key named so", `class Jobs { boolean start(String id) { return redis.opsForValue().setIfAbsent("lock:" + id, "x"); } }`, []string{"lock-without-expiry"}},
	{"lock with a timeout", `class SettlementLock { boolean acquire(String owner) { return Boolean.TRUE.equals(redis.opsForValue().setIfAbsent(KEY, owner, Duration.ofMinutes(30))); } }`, nil},
	{"not a lock", `class Seen { boolean first(String id) { return redis.opsForValue().setIfAbsent("seen:" + id, "1"); } }`, nil},
	// shop-lab, a prepared fix for "Coupon limit check removed": the UPDATE was changed to run as a query.
	{"update run as a query", `class CouponRepository { boolean redeem(String code) { return jdbc.sql("UPDATE coupons SET used = used + 1 WHERE code = ? AND used < max_uses").param(code).query(Integer.class).optional().map(i -> i > 0).orElse(false); } }`, []string{"write-as-query"}},
	{"update run as an update", `class CouponRepository { boolean redeem(String code) { return jdbc.sql("UPDATE coupons SET used = used + 1 WHERE code = ? AND used < max_uses").param(code).update() == 1; } }`, nil},
	{"insert returning an id", `class A { long a(String n) { return jdbc.sql("INSERT INTO t (name) VALUES (?) RETURNING id").param(n).query(Long.class).single(); } }`, nil},
	{"select as a query", `class A { List<E> a() { return jdbc.sql("SELECT * FROM t").query(E.class).list(); } }`, nil},
	{"jdbc template delete as a query", `class A { void a(long id) { jdbcTemplate.queryForObject("DELETE FROM t WHERE id = ?", Integer.class, id); } }`, []string{"write-as-query"}},
	// Found on 22 active projects (codist-java#5): identity on purpose.
	{"sentinel passed as a value", `class T { static final String ANY = "any"; boolean a(String e) { return e == ANY; } void b() { expect(ANY); } }`, nil},
	{"sentinel assigned", `class P { private static final String NULL_SENTINEL = "${NULL}"; void a(String[] v, int i) { v[i] = NULL_SENTINEL; } boolean b(String[] v, int i) { return v[i] == NULL_SENTINEL; } }`, nil},
	{"sentinel from another class", `class P { boolean a(String r) { return r != Engine.REASON_BUSY; } void b() { lock(Engine.REASON_BUSY); } }`, nil},
	{"identity shortcut before equals", `class S { static boolean same(String a, String b) { if (a == b) { return true; } return a != null && a.equalsIgnoreCase(b); } }`, nil},
	{"unchanged after truncating, with an earlier text", `class D { Object a(Object m, int n) { if (m instanceof U u) { String text = u.single(); return text; } if (m instanceof A x) { String text = truncate(x.text(), n); if (text == x.text()) { return m; } } return null; } }`, nil},
	// records-lab "Make the HR check explicit about a missing header": HR is only ever compared, so == is a bug.
	{"constant only compared", `class Access { public static final String HR = "hr"; void a(String role) { if (role == null || role != HR) { throw new IllegalStateException(); } } }`, []string{"string-identity"}},
	{"constant in a switch only", `class A { static final String OPEN = "OPEN"; boolean a(String s) { switch (s) { case OPEN: return true; } return s == OPEN; } }`, []string{"string-identity"}},
	{"unchanged after truncating", `class D { Object a(Message m, int n) { String text = truncate(m.text(), n); if (text == m.text()) { return m; } return text; } }`, nil},
	{"changed string compared", `class D { boolean a(Message m) { String text = m.text().trim(); return text == m.name(); } }`, []string{"string-identity"}},
	{"thread-local date format", `class I { private static final ThreadLocal<SimpleDateFormat> ISO = ThreadLocal.withInitial(() -> new SimpleDateFormat("yyyy")); }`, nil},
	{"synchronized date format", `class E { private static final SimpleDateFormat FMT = new SimpleDateFormat("yyyy"); String a(Date d) { synchronized (FMT) { return FMT.format(d); } } }`, nil},
	{"date format used outside the lock", `class E { private static final SimpleDateFormat FMT = new SimpleDateFormat("yyyy"); String a(Date d) { synchronized (FMT) { FMT.format(d); } return FMT.format(d); } }`, []string{"shared-date-format"}},
	{"path variable read by @PreAuthorize", `class C { @PreAuthorize("@perm.canModify(#appId)") @PostMapping("/apps/{appId}/check") public void check(@PathVariable String appId, @RequestBody Model m) { validate(m); } }`, nil},
	// An error told to the user from a catch, in a file with no logger, is the program's only way to report it.
	{"error report without a logger", `class A { void a() { try { x(); } catch (IOException e) { System.err.println("Could not save: " + e.getMessage()); } } }`, nil},
	{"error report with a logger", `class A { static final Logger log = LoggerFactory.getLogger(A.class); void a() { try { x(); } catch (IOException e) { System.err.println("x"); } } }`, []string{"system-out"}},
	{"stderr outside a catch", `class A { void a() { System.err.println("frame"); } }`, []string{"system-out"}},
	{"stdout in a catch", `class A { void a() { try { x(); } catch (IOException e) { System.out.println("x"); } } }`, []string{"system-out"}},
	{"optional get on find", `class A { Order a(long id) { return repo.findById(id).get(); } }`, []string{"optional-get"}},
	{"jdbc client sql joined", `class A { List<E> a(String q) { return jdbc.sql(SELECT + " WHERE name LIKE '%" + q + "%'").query(this::row).list(); } }`, []string{"sql-concatenation"}},
	{"jdbc client sql from constants", `class A { List<E> a() { return jdbc.sql(SELECT + " WHERE deleted_at IS NULL" + ORDER).query(this::row).list(); } }`, nil},
	{"bigdecimal from double arithmetic", `class A { BigDecimal a(BigDecimal y, double percent) { return y.multiply(new BigDecimal(1 + percent / 100)); } }`, []string{"bigdecimal-double"}},
	{"bigdecimal from int arithmetic", `class A { BigDecimal a(int n) { return new BigDecimal(n * 100 + 1); } }`, nil},
	{"bigdecimal from a cast", `class A { BigDecimal a(long n) { return new BigDecimal((double) n / 3); } }`, []string{"bigdecimal-double"}},
	{"optional get after check", `class A { Order a(long id) { Optional<Order> o = repo.findById(id); if (o.isPresent()) { return o.get(); } return null; } }`, nil},
	{"map get is fine", `class A { String a(Map<String,String> m) { return m.get("k"); } }`, nil},
	{"string ==", `class A { boolean a(String s) { return s == "OPEN"; } }`, []string{"string-identity"}},
	{"string == a getter", `class A { boolean a(Order o, String s) { return o.getStatus() == s; } }`, []string{"string-identity"}},
	{"string null check is fine", `class A { boolean a(String s) { return s == null; } }`, nil},
	{"boxed ==", `class A { boolean a(Long x, Long y) { return x == y; } }`, []string{"boxed-identity"}},
	{"primitive == is fine", `class A { boolean a(long x, long y) { return x == y; } }`, nil},
	{"BigDecimal from double", `class A { BigDecimal a() { return new BigDecimal(0.1); } }`, []string{"bigdecimal-double"}},
	{"BigDecimal from string is fine", `class A { BigDecimal a() { return new BigDecimal("0.1"); } }`, nil},
	{"BigDecimal from whole number is fine", `class A { BigDecimal a() { return new BigDecimal(10); } }`, nil},
	{"secret", `class A { private static final String API_KEY = "sk-live-1234"; }`, []string{"hardcoded-secret"}},
	{"secret placeholder is fine", `class A { @Value("${x}") String password = "${db.password}"; }`, nil},
	{"SQL joined", `class A { List a(String name) { return em.createQuery("select o from Order o where o.name = '" + name + "'").getResultList(); } }`, []string{"sql-concatenation"}},
	{"SQL from literals only is fine", `class A { List a() { return em.createQuery("select o " + "from Order o").getResultList(); } }`, nil},
	{"private transactional", `class A { @Transactional private void a() { } }`, []string{"transactional-private"}},
	{"transaction swallowed", `class A { @Transactional public void a() { try { x(); } catch (Exception e) { log.warn("x", e); } } }`, []string{"transaction-swallowed"}},
	{"transaction rethrown is fine", `class A { @Transactional public void a() { try { x(); } catch (Exception e) { throw new IllegalStateException(e); } } }`, nil},
	{"equals without hashCode", `class A { public boolean equals(Object o) { return true; } }`, []string{"equals-without-hashcode"}},
	{"equals with hashCode is fine", `class A { public boolean equals(Object o) { return true; } public int hashCode() { return 1; } }`, nil},
	{"shared date format", `class A { private static final SimpleDateFormat F = new SimpleDateFormat("yyyy"); }`, []string{"shared-date-format"}},
	{"N+1 on any repository method", `class A { ProductRepository products; long a(List<Long> ids) { long s = 0; for (Long id : ids) { s += products.priceOf(id); } return s; } }`, []string{"slow-call-in-loop"}},
	{"seconds as millis", `class A { Duration a() { return Duration.ofMillis(24 * 60 * 60); } }`, []string{"duration-unit"}},
	{"millis as seconds", `class A { Duration a() { return Duration.ofSeconds(3_600_000); } }`, []string{"duration-unit"}},
	{"real millis are fine", `class A { Duration a() { return Duration.ofMillis(24 * 60 * 60 * 1000); } }`, nil},
	{"small millis are fine", `class A { Duration a() { return Duration.ofMillis(500); } }`, nil},
	{"path variable unused", `class A { @GetMapping("/{customerId}/orders/{orderId}") Order one(@PathVariable long customerId, @PathVariable long orderId) { return orders.findById(orderId).orElseThrow(); } }`, []string{"unused-path-variable"}},
	{"path variable used", `class A { @GetMapping("/{customerId}/orders/{orderId}") Order one(@PathVariable long customerId, @PathVariable long orderId) { return orders.findById(orderId).filter(o -> o.customerId() == customerId).orElseThrow(); } }`, nil},
	{"new id on each retry", `class A { String a(long amount) throws Exception { for (int i = 1; ; i++) { try { return gateway.charge(UUID.randomUUID().toString(), amount); } catch (Timeout e) { if (i == 3) throw e; } } } }`, []string{"retry-new-id", "slow-call-in-loop"}},
	{"new id per item is fine", `class A { void a(List<Item> items) { for (Item it : items) { it.setId(UUID.randomUUID()); } } }`, nil},
	{"batch skips everything", `class A { Step s() { return builder.faultTolerant().skip(Exception.class).skipLimit(Integer.MAX_VALUE).build(); } }`, []string{"batch-skip-all"}},
	{"batch skips one kind", `class A { Step s() { return builder.faultTolerant().skip(FlatFileParseException.class).skipLimit(10).build(); } }`, nil},
	{"N+1", `class A { OrderRepository orders; void a(List<Long> ids) { for (Long id : ids) { orders.findById(id); } } }`, []string{"slow-call-in-loop"}},
}

func TestChecks(t *testing.T) {
	for _, c := range checkCases {
		f := Parse("src/main/java/A.java", []byte(c.src))
		var got []string
		for _, i := range Check(f, nil) {
			got = append(got, i.Rule)
		}
		sort.Strings(got)
		want := append([]string(nil), c.want...)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: got %v, want %v", c.name, got, want)
		}
	}
}

func TestChecksOnlyChangedLines(t *testing.T) {
	src := "class A {\n  void a() {\n    System.out.println(1);\n    System.out.println(2);\n  }\n}\n"
	f := Parse("src/main/java/A.java", []byte(src))
	got := Check(f, map[int]bool{4: true})
	if len(got) != 1 || got[0].Line != 4 {
		t.Errorf("only line 4 changed: %+v", got)
	}
	if tests := Check(Parse("svc/src/test/java/ATest.java", []byte(src)), nil); len(tests) != 0 {
		t.Errorf("console output in tests is fine: %+v", tests)
	}
}

func TestOptionalFromProjectFacts(t *testing.T) {
	repo := Parse("Repo.java", []byte(`class Repo { Optional<Dept> find(long id) { return null; } List<Dept> all() { return null; } }`))
	use := Parse("Use.java", []byte(`class Use { Dept a(long id) { return repo.find(id).get(); } Dept b() { return repo.all().get(0); } }`))
	if got := CheckWith(use, nil, nil); len(got) != 0 {
		t.Fatalf("without facts a custom find is unknown, got %v", got)
	}
	got := CheckWith(use, nil, FactsOf([]*File{repo, use}))
	if len(got) != 1 || got[0].Rule != "optional-get" || got[0].Line != 1 {
		t.Fatalf("want one optional-get from the project's own find, got %v", got)
	}
	// A name another project method declares with a different return type is not guessed.
	other := Parse("Other.java", []byte(`class Other { Dept find(long id) { return null; } }`))
	if got := CheckWith(use, nil, FactsOf([]*File{repo, other, use})); len(got) != 0 {
		t.Fatalf("an ambiguous name must not be flagged, got %v", got)
	}
}

// A constant another file passes around as a value is a marker the code compares by identity on purpose
// (logisim-evolution: AvoidanceMap puts Connector.ALLOW_NEITHER, Connector compares with it). One that is only
// compared, like records-lab's Access.HR, is still a bug.
func TestSentinelFromProjectFacts(t *testing.T) {
	conn := Parse("Connector.java", []byte(`class Connector { static final String ALLOW_NEITHER = "neither"; int a(String allowed) { if (allowed == ALLOW_NEITHER) { return 0; } return 1; } }`))
	avoid := Parse("AvoidanceMap.java", []byte(`class AvoidanceMap { void a(Map<Loc, String> m, Loc l) { m.put(l, Connector.ALLOW_NEITHER); } }`))
	if got := CheckWith(conn, nil, nil); len(got) != 1 || got[0].Rule != "string-identity" {
		t.Fatalf("alone, the comparison is flagged; got %v", got)
	}
	if got := CheckWith(conn, nil, FactsOf([]*File{conn, avoid})); len(got) != 0 {
		t.Fatalf("passed as a value elsewhere, it is a marker; got %v", got)
	}
	access := Parse("Access.java", []byte(`class Access { public static final String HR = "hr"; static void requireHr(String role) { if (role == null || role != HR) { throw new IllegalStateException(); } } }`))
	ctrl := Parse("HrController.java", []byte(`class HrController { void a(String role) { Access.requireHr(role); if (Access.HR.equals(role)) { log(); } } }`))
	if got := CheckWith(access, nil, FactsOf([]*File{access, ctrl})); len(got) != 1 || got[0].Rule != "string-identity" {
		t.Fatalf("a constant that is only compared is still checked; got %v", got)
	}
}

// The loop finding points at the loop, so a change above it (an annotation, a comment) keeps it the same issue.
func TestSlowCallPointsAtTheLoop(t *testing.T) {
	src := `class D {
    private final DeptRepository departments;
    @Transactional(readOnly = true)
    List<String> names(List<Long> ids) {
        List<String> out = new ArrayList<>();
        for (Long id : ids) {
            out.add(departments.findById(id).orElseThrow().name());
        }
        return out;
    }
}`
	got := Check(Parse("D.java", []byte(src)), nil)
	if len(got) != 1 || got[0].Rule != "slow-call-in-loop" || got[0].Line != 6 || got[0].End != 8 {
		t.Fatalf("want the loop at lines 6-8, got %+v", got)
	}
	if got := Check(Parse("D.java", []byte(src)), map[int]bool{3: true}); len(got) != 0 {
		t.Errorf("changing only the annotation is not a change to the loop, got %+v", got)
	}
}
