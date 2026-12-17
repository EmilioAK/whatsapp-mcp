async () => {
  const {items: chats} = await wa.chats({type: "direct", since: "7d"});
  const candidates = [];
  for (const chat of chats) {
    const {items} = await wa.messages({
      chatId: chat.id, skipReactions: true, limit: 1
    });
    const latest = items[0];
    if (latest && !latest.fromMe) {
      candidates.push({name: chat.name, message: latest.text, id: latest.id});
    }
  }
  return candidates;
}
