#!/usr/bin/env python3
"""Makes the data of the benchmark (data.rdf.gz, in the format of dgraph export) and its requests (cases.json).

usage: bench/generate.py <directory> [size]      size 1 gives about 600,000 nodes

The seed is fixed: the same size gives the same files. The numbers of links and the words follow a power law, because a few
authors sell most of the books, and a few words make most of the texts.
"""
import gzip, itertools, json, pathlib, random, sys

out = pathlib.Path(sys.argv[1])
size = float(sys.argv[2]) if len(sys.argv) > 2 else 1
out.mkdir(parents=True, exist_ok=True)
random.seed(42)

SYLLABLES = "ba be bo ca co da de do fa fe ga go ha la le li lo ma me mi mo na ne no pa pe po ra re ri ro sa se so ta te ti to va ve vo".split()
WORDS = list(dict.fromkeys("".join(random.choices(SYLLABLES, k=random.choice([2, 2, 3, 3, 4]))) for _ in range(9000)))
KNOWN = ("river winter garden shadow history letter mountain silent ocean memory secret island machine kingdom journey stone "
         "forest mirror summer clock bridge music doctor captain market window desert harbor language painter").split()
WORDS = [w for pair in itertools.zip_longest(KNOWN, WORDS) for w in pair if w]
WEIGHTS = list(itertools.accumulate(1 / (i + 4) ** 0.8 for i in range(len(WORDS))))


def text(n):
    return " ".join(random.choices(WORDS, cum_weights=WEIGHTS, k=n))


def few(most):
    """A small number, sometimes a large one."""
    return min(most, int(random.paretovariate(1.1)))


def popular(n):
    return min(n - 1, int(n * random.random() ** 2.2))


def date(first, last):
    return "%d-%02d-%02dT%02d:%02d:00Z" % (random.randint(first, last), random.randint(1, 12), random.randint(1, 28), random.randrange(24), random.randrange(60))


count = {k: max(20, int(v * size)) for k, v in {"Publisher": 800, "Author": 20000, "Category": 300, "Book": 60000, "Customer": 50000, "Order": 130000, "Review": 110000}.items()}
uids = itertools.count(1)
first = {k: [next(uids) for _ in range(n)] for k, n in count.items()}
nodes = 0
f = gzip.open(out / "data.rdf.gz", "wt", compresslevel=3)


def write(kind, uid, **values):
    global nodes
    nodes += 1
    lines = ['<0x%x> <dgraph.type> "%s" .\n' % (uid, kind)]
    for name, v in values.items():
        if isinstance(v, str):
            stamp = "^^<xs:dateTime>" if name in ("published", "joined", "placed", "written") else ""
            lines.append('<0x%x> <%s.%s> %s%s .\n' % (uid, kind, name, json.dumps(v), stamp))
        else:
            lines.append('<0x%x> <%s.%s> "%s"^^<xs:%s> .\n' % (uid, kind, name, v, "int" if isinstance(v, int) else "float"))
    f.writelines(lines)


def link(a, forward, b, back):
    """Dgraph keeps both sides of @hasInverse."""
    f.write("<0x%x> <%s> <0x%x> .\n<0x%x> <%s> <0x%x> .\n" % (a, forward, b, b, back, a))


countries = ["CA", "FR", "US", "GB", "DE", "JP", "BR", "IN", "SN", "MX"]
publishers = ["%s press %d" % (text(1), i) for i in range(count["Publisher"])]
for uid, name in zip(first["Publisher"], publishers):
    write("Publisher", uid, name=name, country=random.choice(countries))
authors = ["author-%d" % i for i in range(count["Author"])]
for uid, handle in zip(first["Author"], authors):
    write("Author", uid, handle=handle, name=text(2).title(), bio=text(random.randint(20, 60)), born=random.randint(1900, 2005))
categories = ["%s %d" % (text(1), i) for i in range(count["Category"])]
for uid, name in zip(first["Category"], categories):
    write("Category", uid, name=name)
books = ["978%010d" % i for i in range(count["Book"])]
languages = ["en"] * 6 + ["fr"] * 2 + ["de", "es", "ja", "pt"]
for i, (uid, isbn) in enumerate(zip(first["Book"], books)):
    write("Book", uid, isbn=isbn, title="%s %d" % (text(random.randint(1, 5)).capitalize(), i), summary=text(random.randint(40, 150)), language=random.choice(languages),
          status=random.choices(["AVAILABLE", "BACKORDER", "OUT_OF_PRINT"], [80, 5, 15])[0], pages=random.randint(40, 900), price=round(random.uniform(4, 90), 2), published=date(1980, 2025))
    link(uid, "Book.publisher", first["Publisher"][popular(count["Publisher"])], "Publisher.books")
    for a in {popular(count["Author"]) for _ in range(few(4))}:
        link(uid, "Book.authors", first["Author"][a], "Author.books")
    for c in {popular(count["Category"]) for _ in range(random.randint(1, 3))}:
        link(uid, "Book.categories", first["Category"][c], "Category.books")
customers = ["reader%d@example.com" % i for i in range(count["Customer"])]
for uid, email in zip(first["Customer"], customers):
    write("Customer", uid, email=email, name=text(2).title(), joined=date(2015, 2025))
for i, uid in enumerate(first["Order"]):
    write("Order", uid, number="O-%07d" % i, placed=date(2018, 2025), status=random.choices(["NEW", "PAID", "SHIPPED", "CANCELLED"], [2, 5, 88, 5])[0])
    link(uid, "Order.customer", first["Customer"][popular(count["Customer"])], "Customer.orders")
    for k in range(few(12)):
        line = next(uids)
        write("OrderLine", line, key="O-%07d/%d" % (i, k), quantity=random.randint(1, 4), price=round(random.uniform(4, 90), 2))
        f.write("<0x%x> <OrderLine.book> <0x%x> .\n" % (line, first["Book"][popular(count["Book"])]))
        link(line, "OrderLine.order", uid, "Order.lines")
for i, uid in enumerate(first["Review"]):
    write("Review", uid, key="R-%07d" % i, stars=random.choices([1, 2, 3, 4, 5], [5, 5, 15, 35, 40])[0], written=date(2018, 2025), text=text(random.randint(10, 120)))
    link(uid, "Review.book", first["Book"][popular(count["Book"])], "Book.reviews")
    link(uid, "Review.customer", first["Customer"][popular(count["Customer"])], "Customer.reviews")
f.close()

cases = []


def case(name, about, query, variables, **more):
    cases.append({"name": name, "about": about, "bodies": [{"query": query, "variables": v} for v in variables], **more})


some = lambda l, n: random.sample(l, min(n, len(l)))
case("get", "One node by its `@id`", "query($id: String!) { getBook(isbn: $id) { isbn title language status pages price published } }", [{"id": b} for b in some(books, 500)])
case("list", "Two filters, a sort, a page of 50", "query($l: String!, $n: Int!) { queryBook(filter: {language: {eq: $l}, status: {eq: AVAILABLE}}, order: {asc: title}, first: 50, offset: $n) { isbn title pages price } }",
     [{"l": l, "n": n} for l in sorted(set(languages)) for n in range(0, 200, 50)])
case("regexp", "A regular expression, sorted, 50 nodes", "query($r: String!) { queryBook(filter: {title: {regexp: $r}}, order: {asc: title}, first: 50) { isbn title } }", [{"r": "/%s/i" % w} for w in KNOWN])
case("terms", "All of two words in a title", "query($t: String!) { queryBook(filter: {title: {allofterms: $t}}, order: {asc: title}, first: 50) { isbn title } }", [{"t": " ".join(some(KNOWN, 2))} for _ in range(60)])
case("fulltext", "All of two words in long texts", "query($t: String!) { queryReview(filter: {text: {alloftext: $t}}, order: {asc: written}, first: 20) { key stars text } }", [{"t": " ".join(some(KNOWN, 2))} for _ in range(60)])
case("nest2", "An author and the books", "query($id: String!) { getAuthor(handle: $id) { handle name books { isbn title price } } }", [{"id": a} for a in some(authors, 500)])
case("nest4", "A customer, the orders, the lines, the books", "query($id: String!) { getCustomer(email: $id) { name orders(order: {desc: placed}, first: 20) { number placed lines { quantity price book { isbn title } } } } }",
     [{"id": c} for c in some(customers, 500)])
case("nest6", "Six levels, a page at each one", "query($id: String!) { getCategory(name: $id) { name books(order: {asc: title}, first: 5) { title authors { name books(order: {asc: title}, first: 5) { title reviews(order: {asc: written}, first: 5) { stars customer { name } } } } } } }",
     [{"id": c} for c in some(categories, 200)])
case("fanout", "100 publishers with all their books and reviews", "query($n: Int!) { queryPublisher(order: {asc: name}, first: 100, offset: $n) { name books { title reviews { stars } } } }", [{"n": n} for n in range(0, max(1, count["Publisher"] - 99), 100)])
case("cascade", "Books that have a review of 1 star", "query($l: String!) { queryBook(filter: {language: {eq: $l}}, order: {asc: title}, first: 20) @cascade { title reviews(filter: {stars: {eq: 1}}) { stars } } }", [{"l": l} for l in sorted(set(languages))])
case("count", "Count the nodes of a filter", "query($s: OrderStatus!) { aggregateOrder(filter: {status: {eq: $s}}) { count } }", [{"s": s} for s in ("NEW", "PAID", "SHIPPED", "CANCELLED")])
case("aggregate", "Mean, minimum and maximum of a filter", "query($l: String!) { aggregateBook(filter: {language: {eq: $l}}) { count priceAvg pagesMin pagesMax } }", [{"l": l} for l in sorted(set(languages))])


ADD = "mutation($in: [AddOrderInput!]!) { addOrder(input: $in, upsert: true) { numUids order { number customer { email } } } }"


def batch(numbers, tag=""):
    """The orders of these numbers. bench/main.go replaces @U, so that each request has lines of its own."""
    return {"in": [{"number": "W-%05d" % n, "placed": "2026-01-01T00:00:00Z", "status": "NEW", "customer": {"email": customers[n % len(customers)]},
                    "lines": [{"key": "W-%05d/%d%s" % (n, k, tag), "quantity": 1 + k, "price": 10.5, "book": {"isbn": books[(n + k) % len(books)]}} for k in range(3)]} for n in numbers]}


case("upsert", "Upsert an order with 3 new lines", ADD, [batch([random.randrange(5000)], "-@U") for _ in range(500)], writes=True)
case("upsert100", "The same, 100 orders at a time", ADD, [batch(range(k, k + 100), "-@U") for k in range(0, 5000, 100)], writes=True, levels="1,4")
case("resend100", "Send 100 orders again, unchanged", ADD, [batch(range(k, k + 100)) for k in range(5000, 7000, 100)], writes=True, levels="1,4", prepare=True)
json.dump(cases, open(out / "cases.json", "w"))
print("%d nodes, %d cases" % (nodes, len(cases)))
