// Fictional sample data for the MongoDB bundled in docker-compose.yml.
// The mongo image runs this once, while its data volume is still empty.

// Fixed seed and fixed dates, so every install gets the same documents.
let state = 0x5eed;
function random() {
  state = (state + 0x6d2b79f5) | 0;
  let t = Math.imul(state ^ (state >>> 15), 1 | state);
  t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
  return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
}
const int = (min, max) => min + Math.floor(random() * (max - min + 1));
const pick = (list) => list[int(0, list.length - 1)];
const money = (n) => Math.round(n * 100) / 100;

const END = Date.UTC(2026, 11, 1);
const DAY = 86400000;
const daysBefore = (max, min = 0) => new Date(END - min * DAY - Math.floor(random() * (max - min) * DAY));
const hex = (n, width) => n.toString(16).padStart(width, "0");
// kind keeps the ids of different collections apart.
const oid = (date, kind, n) => new ObjectId(hex(date.getTime() / 1000 | 0, 8) + hex(kind, 2) + hex(n, 14));

const shop = db.getSiblingDB("shop");

shop.createCollection("products", {
  validator: {
    $jsonSchema: {
      bsonType: "object",
      required: ["sku", "name", "category", "price", "stock"],
      properties: {
        sku: { bsonType: "string", pattern: "^[A-Z]{3}-[0-9]{4}$" },
        name: { bsonType: "string", minLength: 1 },
        category: { bsonType: "string" },
        price: { bsonType: "decimal", minimum: 0 },
        stock: { bsonType: "int", minimum: 0 },
        tags: { bsonType: "array", items: { bsonType: "string" } },
        active: { bsonType: "bool" },
      },
    },
  },
});

const products = [
  ["KEY", "Tactile Mechanical Keyboard", "keyboards", 129.0, ["wireless", "hot-swap"]],
  ["KEY", "Low-Profile Keyboard", "keyboards", 99.5, ["wireless"]],
  ["MOU", "Vertical Ergonomic Mouse", "mice", 59.9, ["ergonomic"]],
  ["MOU", "Lightweight Travel Mouse", "mice", 34.0, ["wireless", "travel"]],
  ["MON", "27-inch 4K Monitor", "monitors", 449.0, ["usb-c"]],
  ["MON", "34-inch Ultrawide Monitor", "monitors", 629.99, ["usb-c", "curved"]],
  ["AUD", "Noise-Cancelling Headphones", "audio", 249.0, ["wireless", "travel"]],
  ["AUD", "USB Condenser Microphone", "audio", 119.0, ["streaming"]],
  ["CAM", "1080p Webcam", "video", 74.95, ["streaming"]],
  ["DOC", "Thunderbolt Dock", "accessories", 219.0, ["usb-c"]],
  ["ACC", "Aluminium Laptop Stand", "accessories", 45.0, ["ergonomic", "travel"]],
  ["ACC", "Felt Desk Mat", "accessories", 24.5, []],
  ["LAM", "Monitor Light Bar", "lighting", 89.0, ["usb-c"]],
  ["CHA", "Mesh Task Chair", "furniture", 329.0, ["ergonomic"]],
  ["DSK", "Standing Desk Frame", "furniture", 399.0, ["ergonomic"]],
  ["CAB", "Braided USB-C Cable", "accessories", 14.99, ["usb-c", "travel"]],
].map(([code, name, category, price, tags], i) => ({
  _id: oid(new Date(END - 400 * DAY), 1, i),
  sku: code + "-" + int(1000, 9999),
  name,
  category,
  price: Decimal128(price.toFixed(2)),
  stock: int(0, 250),
  tags,
  active: i !== 11,
  updatedAt: daysBefore(90),
}));
shop.products.insertMany(products);
shop.products.createIndex({ sku: 1 }, { unique: true });

const FIRST = ["Ada", "Bruno", "Chiara", "Dmitri", "Elif", "Farah", "Goran", "Hana", "Ivo", "Jun", "Kofi", "Lena", "Mateo", "Nadia", "Omar", "Priya", "Quinn", "Rosa", "Sven", "Tala", "Uma", "Viktor", "Wen", "Yara"];
const LAST = ["Almeida", "Berg", "Castro", "Dubois", "Eriksen", "Fischer", "Garcia", "Haddad", "Ito", "Jansen", "Kowalski", "Larsen", "Mensah", "Novak", "Okafor", "Petrov", "Rossi", "Silva", "Tanaka", "Vu"];
const CITIES = [["Berlin", "DE"], ["Lisbon", "PT"], ["Toronto", "CA"], ["Austin", "US"], ["Osaka", "JP"], ["Nairobi", "KE"], ["Melbourne", "AU"], ["Hanoi", "VN"], ["Lyon", "FR"], ["Recife", "BR"]];

const customers = Array.from({ length: 240 }, (_, i) => {
  const first = pick(FIRST);
  const last = pick(LAST);
  const [city, country] = pick(CITIES);
  const createdAt = daysBefore(720, 365);
  return {
    _id: oid(createdAt, 2, i),
    name: first + " " + last,
    email: `${first}.${last}${i}@example.com`.toLowerCase(),
    tier: pick(["free", "free", "free", "plus", "plus", "business"]),
    address: { city, country },
    marketingOptIn: random() < 0.4,
    createdAt,
  };
});
shop.customers.insertMany(customers);
shop.customers.createIndex({ email: 1 }, { unique: true });

const lines = (max) =>
  Array.from({ length: int(1, max) }, () => {
    const p = pick(products);
    return { productId: p._id, sku: p.sku, qty: int(1, 3), price: Double(Number(p.price.toString())) };
  });

const STATUS = ["paid", "paid", "paid", "paid", "shipped", "shipped", "shipped", "pending", "cancelled", "refunded"];
// Sorted, so order numbers grow with time.
const placedAt = Array.from({ length: 1200 }, () => daysBefore(365)).sort((a, b) => a - b);
shop.orders.insertMany(
  placedAt.map((createdAt, i) => {
    const items = lines(4);
    return {
      _id: oid(createdAt, 3, i),
      number: "ORD-" + (10000 + i),
      customerId: pick(customers)._id,
      status: pick(STATUS),
      items,
      total: Double(money(items.reduce((sum, l) => sum + l.qty * l.price.valueOf(), 0))),
      currency: pick(["EUR", "EUR", "USD", "USD", "GBP"]),
      createdAt,
    };
  })
);
shop.orders.createIndex({ number: 1 }, { unique: true });
shop.orders.createIndex({ status: 1, createdAt: -1 });
shop.orders.createIndex({ customerId: 1 });

shop.carts.insertMany(
  Array.from({ length: 60 }, (_, i) => {
    const updatedAt = daysBefore(14);
    return { _id: oid(updatedAt, 4, i), customerId: customers[i * 4]._id, items: lines(3), updatedAt };
  })
);

const REVIEWS = [
  [5, "Exactly what my desk needed"],
  [5, "Great build quality"],
  [4, "Very good, minor nitpicks"],
  [4, "Solid value for the price"],
  [3, "Does the job"],
  [2, "Not as described"],
  [1, "Stopped working after a week"],
];
shop.reviews.insertMany(
  Array.from({ length: 320 }, (_, i) => {
    const [rating, title] = pick(REVIEWS);
    const createdAt = daysBefore(300);
    return { _id: oid(createdAt, 5, i), productId: pick(products)._id, customerId: pick(customers)._id, rating, title, createdAt };
  })
);
shop.reviews.createIndex({ productId: 1, createdAt: -1 });

shop.createView("paid_orders", "orders", [
  { $match: { status: "paid" } },
  { $project: { number: 1, customerId: 1, total: 1, currency: 1, createdAt: 1 } },
]);

const analytics = db.getSiblingDB("analytics");

shop.orders.aggregate([
  { $match: { status: { $in: ["paid", "shipped"] } } },
  {
    $group: {
      _id: { $dateToString: { format: "%Y-%m-%d", date: "$createdAt" } },
      orders: { $sum: 1 },
      revenue: { $sum: "$total" },
    },
  },
  { $set: { revenue: { $round: ["$revenue", 2] } } },
  { $out: { db: "analytics", coll: "daily_sales" } },
]);

analytics.events.insertMany(
  Array.from({ length: 2000 }, (_, i) => {
    const at = daysBefore(30);
    const type = pick(["page_view", "page_view", "page_view", "search", "add_to_cart", "checkout"]);
    return {
      _id: oid(at, 6, i),
      type,
      sessionId: "s-" + hex(int(1, 400), 4),
      device: pick(["desktop", "desktop", "mobile", "tablet"]),
      durationMs: int(40, 9000),
      at,
    };
  })
);
analytics.events.createIndex({ type: 1, at: -1 });

print("BsonDeck sample data loaded: databases shop and analytics.");
