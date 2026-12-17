() => {
  // Find direct chats with incoming payment mentions on at least two UTC dates.
  const chats = new Map();
  let offset = 0;
  do {
    const page = wa.search({
      anyOf: ["Tikkie", "betaalverzoek"], type: "direct", fromMe: false, limit: 50, offset
    });
    for (const row of page.items) {
      if (!chats.has(row.chatId)) chats.set(row.chatId, {id: row.id, days: new Set()});
      chats.get(row.chatId).days.add(row.at.slice(0, 10));
    }
    offset = page.nextOffset;
  } while (offset !== undefined);
  const hits = [...chats.values()].filter(x => x.days.size >= 2).slice(0, 5);
  return hits.map(x => ({
    matchingDays: x.days.size,
    context: wa.context({id: x.id, before: 1, after: 1}).items
  }));
}
