import sqlite3
import subprocess
import sys
import time
from datetime import datetime
from dataclasses import dataclass
from typing import Any, Dict, Optional, List, Tuple
import os.path
import requests
import json
import audio
import os
import unicodedata

# MESSAGES_DB_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', 'whatsapp-bridge', 'store', 'messages.db')
WHATSAPP_API_BASE_URL = "http://localhost:8080/api"

# All calls to the Go bridge go through this session, so the bearer token (when the
# bridge runs with -token-file) is attached in one place.
_http = requests.Session()


def configure_api(base_url: Optional[str] = None, token_file: Optional[str] = None) -> None:
    """Point the client at a bridge (URL like http://127.0.0.1:8081/api) and load its token."""
    global WHATSAPP_API_BASE_URL
    if base_url:
        WHATSAPP_API_BASE_URL = base_url.rstrip("/")
    if token_file:
        with open(os.path.expanduser(token_file)) as f:
            token = f.read().strip()
        if not token:
            raise ValueError(f"Token file {token_file} is empty")
        _http.headers["Authorization"] = f"Bearer {token}"

# WhatsApp Desktop native database (macOS) — fallback for recent messages
CHATSTORAGE_DB_PATH = os.path.expanduser(
    "~/Library/Group Containers/group.net.whatsapp.WhatsApp.shared/ChatStorage.sqlite"
)
# Apple epoch offset: Core Data NSDate uses 2001-01-01 as epoch
APPLE_EPOCH_OFFSET = 978307200

_global_attachments_path = None

def initialize_attachments_path(path: str) -> None:
    global _global_attachments_path
    if not os.path.isabs(path):
        # Or raise an error, or try to make it absolute based on some convention
        # For now, let's assume the input path from main.py is already absolute as per arg help text
        print(f"Warning: Attachments path '{path}' is not absolute. This might lead to unexpected behavior.")
    _global_attachments_path = path
    # You could add a check here to see if the path exists or try to create it,
    # but the Go bridge is primarily responsible for creating it.
    # For the Python side, it's mainly for constructing the DB path.

def get_messages_db_path() -> str:
    if _global_attachments_path is None:
        raise ValueError("Attachments path has not been initialized. Call initialize_attachments_path() first.")
    # The messages.db is directly inside the _global_attachments_path, 
    # consistent with how the Go bridge will now store it (e.g., /custom_path/messages.db)
    return os.path.join(_global_attachments_path, 'messages.db')

@dataclass
class Message:
    timestamp: datetime
    sender: str
    content: str
    is_from_me: bool
    chat_jid: str
    id: str
    chat_name: Optional[str] = None
    media_type: Optional[str] = None

@dataclass
class Chat:
    jid: str
    name: Optional[str]
    last_message_time: Optional[datetime]
    last_message: Optional[str] = None
    last_sender: Optional[str] = None
    last_is_from_me: Optional[bool] = None

    @property
    def is_group(self) -> bool:
        """Determine if chat is a group based on JID pattern."""
        return self.jid.endswith("@g.us")

@dataclass
class Contact:
    phone_number: str
    name: Optional[str]
    jid: str

@dataclass
class MessageContext:
    message: Message
    before: List[Message]
    after: List[Message]


def _normalize_search_text(value: Optional[str]) -> str:
    """Lowercase and strip diacritics for accent-insensitive search."""
    if not value:
        return ""
    decomposed = unicodedata.normalize("NFKD", value)
    without_marks = "".join(
        char for char in decomposed
        if not unicodedata.combining(char)
    )
    return without_marks.casefold()


# In-process cache for resolved names (LID/JID -> display name). Avoids a fresh
# DB connection + queries on every message for senders we've already resolved.
# Lives for the server process lifetime; cleared on restart.
_SENDER_NAME_CACHE: dict = {}


def _is_real_name(s) -> bool:
    """A real contact name contains at least one letter. The bridge sometimes
    stores chats.name as a bare LID/phone number (corrupted during the WhatsApp
    @lid migration, e.g. when you start a new chat the outgoing sender's own LID
    gets written as the chat name). Such numeric 'names' must be rejected."""
    return bool(s) and any(c.isalpha() for c in str(s))


def get_sender_name(sender_jid: str) -> str:
    if not sender_jid:
        return sender_jid
    if sender_jid in _SENDER_NAME_CACHE:
        return _SENDER_NAME_CACHE[sender_jid]

    result_name = sender_jid
    conn = None
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        phone_part = sender_jid.split('@')[0] if '@' in sender_jid else sender_jid

        # 1) Exact JID in chats - but only accept a REAL name (with letters).
        #    A numeric chats.name is a corrupted LID, so we ignore it and resolve below.
        cursor.execute("SELECT name FROM chats WHERE jid = ? LIMIT 1", (sender_jid,))
        row = cursor.fetchone()
        if row and _is_real_name(row[0]):
            result_name = row[0]
        else:
            # 2) LID -> PN: resolve the mapping FIRST (no inner join - the PN chat
            #    row may not exist even when the mapping does), then look up its
            #    real name separately. Prefer the PN's real name; else the PN
            #    number (still better than a bare LID).
            lid_full = sender_jid if '@' in sender_jid else sender_jid + '@lid'
            cursor.execute("SELECT pn_jid FROM jid_mappings WHERE lid_jid = ? LIMIT 1", (lid_full,))
            row = cursor.fetchone()
            if row and row[0]:
                pn_jid = row[0]
                cursor.execute("SELECT name FROM chats WHERE jid = ? LIMIT 1", (pn_jid,))
                nrow = cursor.fetchone()
                if nrow and _is_real_name(nrow[0]):
                    result_name = nrow[0]
                else:
                    result_name = pn_jid.split('@')[0]  # real PN number, better than a LID
            else:
                # 3) Fallback: any 1:1 chat whose JID contains this number, with a real name.
                cursor.execute("""
                    SELECT name FROM chats
                    WHERE jid LIKE ? AND jid NOT LIKE '%@g.us'
                    LIMIT 1
                """, (f"%{phone_part}%",))
                nrow = cursor.fetchone()
                if nrow and _is_real_name(nrow[0]):
                    result_name = nrow[0]
                else:
                    result_name = phone_part

    except sqlite3.Error as e:
        print(f"Database error while getting sender name: {e}")
        result_name = sender_jid
    finally:
        if conn is not None:
            conn.close()

    _SENDER_NAME_CACHE[sender_jid] = result_name
    return result_name

def format_message(message: Message, show_chat_info: bool = True) -> None:
    """Print a single message with consistent formatting."""
    output = ""
    
    if show_chat_info and message.chat_name:
        # chats.name can be a corrupted numeric LID for @lid chats - resolve it
        # the same way we resolve senders (LID -> PN real name).
        chat_display = message.chat_name if _is_real_name(message.chat_name) else get_sender_name(message.chat_jid)
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] [ID: {message.id}] Chat: {chat_display} "
    else:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] [ID: {message.id}] "

    content_prefix = ""
    if hasattr(message, 'media_type') and message.media_type:
        content_prefix = f"[{message.media_type} - Chat JID: {message.chat_jid}] "

    try:
        sender_name = get_sender_name(message.sender) if not message.is_from_me else "Me"
        output += f"From: {sender_name}: {content_prefix}{message.content}\n"
    except Exception as e:
        print(f"Error formatting message: {e}")
    return output

def format_messages_list(messages: List[Message], show_chat_info: bool = True) -> None:
    output = ""
    if not messages:
        output += "No messages to display."
        return output
    
    for message in messages:
        output += format_message(message, show_chat_info)
    return output

def _resolve_jids(chat_jid: str) -> list:
    """Return all known JIDs for a contact (PN + LID or vice versa)."""
    jids = [chat_jid]
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cur = conn.cursor()
        if chat_jid.endswith('@s.whatsapp.net'):
            cur.execute("SELECT lid_jid FROM jid_mappings WHERE pn_jid = ?", (chat_jid,))
            for row in cur.fetchall():
                jids.append(row[0])
        elif chat_jid.endswith('@lid'):
            cur.execute("SELECT pn_jid FROM jid_mappings WHERE lid_jid = ?", (chat_jid,))
            for row in cur.fetchall():
                jids.append(row[0])
        conn.close()
    except sqlite3.Error:
        pass
    return jids


def _chatstorage_available() -> bool:
    """Check if WhatsApp Desktop ChatStorage.sqlite exists and is readable."""
    return os.path.isfile(CHATSTORAGE_DB_PATH)


_CHATSTORAGE_WORKER = '''
import sqlite3, json, sys, os
APPLE_EPOCH = 978307200
params = json.loads(sys.argv[1])
path = os.path.expanduser("~/Library/Group Containers/group.net.whatsapp.WhatsApp.shared/ChatStorage.sqlite")
conn = sqlite3.connect(f"file:{path}?mode=ro", uri=True, timeout=2)
cur = conn.cursor()
sql_parts = ["""SELECT ZMESSAGEDATE, ZISFROMME, ZFROMJID, ZTEXT,
    cs.ZCONTACTJID, cs.ZPARTNERNAME, m.ZSTANZAID, m.ZMESSAGETYPE
    FROM ZWAMESSAGE m JOIN ZWACHATSESSION cs ON m.ZCHATSESSION = cs.Z_PK"""]
where, p = [], []
if params.get("chat_jid"):
    where.append("cs.ZCONTACTJID = ?"); p.append(params["chat_jid"])
if params.get("after_ts"):
    where.append("m.ZMESSAGEDATE > ?"); p.append(params["after_ts"] - APPLE_EPOCH)
if params.get("before_ts"):
    where.append("m.ZMESSAGEDATE < ?"); p.append(params["before_ts"] - APPLE_EPOCH)
if params.get("query_text"):
    where.append("LOWER(m.ZTEXT) LIKE LOWER(?)"); p.append(f"%{params['query_text']}%")
where += ["m.ZTEXT IS NOT NULL", "m.ZMESSAGETYPE IN (0, 1, 2, 3, 5)"]
sql_parts.append("WHERE " + " AND ".join(where))
sql_parts.append("ORDER BY m.ZMESSAGEDATE DESC")
sql_parts.append("LIMIT ? OFFSET ?")
p += [params.get("limit", 20), params.get("page", 0) * params.get("limit", 20)]
cur.execute(" ".join(sql_parts), tuple(p))
rows = cur.fetchall()
conn.close()
media_map = {0: None, 1: "image", 2: "video", 3: "audio", 5: "document"}
out = []
for r in rows:
    ts = r[0] + APPLE_EPOCH if r[0] else 0
    media = media_map.get(r[7])
    out.append({"timestamp": ts, "is_from_me": bool(r[1]),
        "sender": r[2] if r[2] and not r[1] else (r[4] or ""),
        "content": r[3] or (f"[{media}]" if media else ""),
        "chat_jid": r[4] or "", "id": r[6] or f"cs_{int(ts)}",
        "chat_name": r[5], "media_type": media})
print(json.dumps(out))
'''


def _query_chatstorage_messages(
    after: Optional[datetime] = None,
    before: Optional[datetime] = None,
    chat_jid: Optional[str] = None,
    query_text: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
) -> List[Message]:
    """Query WhatsApp Desktop ChatStorage.sqlite in subprocess with timeout."""
    if not _chatstorage_available():
        return []
    params = {"limit": limit, "page": page}
    if chat_jid:
        params["chat_jid"] = chat_jid
    if after:
        params["after_ts"] = after.timestamp()
    if before:
        params["before_ts"] = before.timestamp()
    if query_text:
        params["query_text"] = query_text
    try:
        result = subprocess.run(
            [sys.executable, "-c", _CHATSTORAGE_WORKER, json.dumps(params)],
            capture_output=True, timeout=3, text=True
        )
        if result.returncode == 0 and result.stdout.strip():
            rows = json.loads(result.stdout)
            return [Message(
                timestamp=datetime.fromtimestamp(r["timestamp"]),
                sender=r["sender"], content=r["content"],
                is_from_me=r["is_from_me"], chat_jid=r["chat_jid"],
                id=r["id"], chat_name=r.get("chat_name"),
                media_type=r.get("media_type"),
            ) for r in rows]
    except subprocess.TimeoutExpired:
        print("ChatStorage fallback timed out (subprocess killed)")
    except Exception as e:
        print(f"ChatStorage fallback error: {e}")
    return []


def _query_chatstorage_chats(
    query_text: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
) -> List[Chat]:
    """Query WhatsApp Desktop ChatStorage.sqlite for chats."""
    if not _chatstorage_available():
        return []
    try:
        conn = sqlite3.connect(f"file:{CHATSTORAGE_DB_PATH}?mode=ro", uri=True)
        cursor = conn.cursor()

        sql_parts = ["""
            SELECT
                ZCONTACTJID,
                ZPARTNERNAME,
                ZLASTMESSAGEDATE,
                ZLASTMESSAGETEXT
            FROM ZWACHATSESSION
        """]
        where = []
        params = []

        if query_text:
            where.append("(LOWER(ZPARTNERNAME) LIKE LOWER(?) OR ZCONTACTJID LIKE ?)")
            params.extend([f"%{query_text}%", f"%{query_text}%"])

        where.append("ZCONTACTJID IS NOT NULL")

        if where:
            sql_parts.append("WHERE " + " AND ".join(where))

        sql_parts.append("ORDER BY ZLASTMESSAGEDATE DESC")
        offset = page * limit
        sql_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])

        cursor.execute(" ".join(sql_parts), tuple(params))
        rows = cursor.fetchall()

        result = []
        for row in rows:
            jid, name, last_date_apple, last_text = row
            last_time = None
            if last_date_apple:
                unix_ts = last_date_apple + APPLE_EPOCH_OFFSET
                last_time = datetime.fromtimestamp(unix_ts)
            result.append(Chat(
                jid=jid or "",
                name=name,
                last_message_time=last_time,
                last_message=last_text,
            ))
        return result
    except sqlite3.Error as e:
        print(f"ChatStorage chats fallback error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def _query_chatstorage_contacts(query_text: str) -> List[Contact]:
    """Search contacts in WhatsApp Desktop ChatStorage.sqlite."""
    if not _chatstorage_available():
        return []
    try:
        conn = sqlite3.connect(f"file:{CHATSTORAGE_DB_PATH}?mode=ro", uri=True)
        conn.create_function("normalize_search", 1, _normalize_search_text)
        cursor = conn.cursor()

        pattern = f"%{_normalize_search_text(query_text)}%"
        cursor.execute("""
            SELECT ZCONTACTJID, ZPARTNERNAME
            FROM ZWACHATSESSION
            WHERE (normalize_search(ZPARTNERNAME) LIKE ? OR normalize_search(ZCONTACTJID) LIKE ?)
              AND ZCONTACTJID NOT LIKE '%@g.us'
              AND ZCONTACTJID IS NOT NULL
            ORDER BY ZPARTNERNAME
            LIMIT 50
        """, (pattern, pattern))

        result = []
        for jid, name in cursor.fetchall():
            result.append(Contact(
                phone_number=jid.split('@')[0] if jid else "",
                name=name,
                jid=jid or "",
            ))
        return result
    except sqlite3.Error as e:
        print(f"ChatStorage contacts fallback error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def _normalize_timestamp(ts: datetime) -> datetime:
    """Strip timezone info for consistent comparison."""
    if ts.tzinfo is not None:
        return ts.replace(tzinfo=None)
    return ts


def _deduplicate_chats_by_mapping(chats: List[Chat]) -> List[Chat]:
    """Merge chats that are the same contact under different JIDs (PN vs LID)."""
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cur = conn.cursor()
        cur.execute("SELECT lid_jid, pn_jid FROM jid_mappings")
        lid_to_pn = {row[0]: row[1] for row in cur.fetchall()}
        pn_names = {}
        for lid_jid, pn_jid in lid_to_pn.items():
            cur.execute("SELECT name FROM chats WHERE jid = ?", (pn_jid,))
            row = cur.fetchone()
            if row and row[0]:
                pn_names[pn_jid] = row[0]
        conn.close()
    except sqlite3.Error:
        return chats

    canonical = {}
    for chat in chats:
        key = lid_to_pn.get(chat.jid, chat.jid)
        if chat.jid in lid_to_pn and key in pn_names:
            chat.name = pn_names[key]
        if key in canonical:
            existing = canonical[key]
            if chat.last_message_time and (not existing.last_message_time or chat.last_message_time > existing.last_message_time):
                chat.name = chat.name or existing.name
                canonical[key] = chat
        else:
            canonical[key] = chat
    return sorted(canonical.values(), key=lambda c: c.last_message_time or datetime.min, reverse=True)


def _merge_messages(primary: List[Message], fallback: List[Message]) -> List[Message]:
    """Merge two message lists, dedup by id, sort by timestamp DESC."""
    seen_ids = set()
    merged = []
    for msg in primary:
        if msg.id not in seen_ids:
            seen_ids.add(msg.id)
            merged.append(msg)
    for msg in fallback:
        if msg.id not in seen_ids:
            seen_ids.add(msg.id)
            merged.append(msg)
    merged.sort(key=lambda m: _normalize_timestamp(m.timestamp), reverse=True)
    return merged


def list_messages(
    after: Optional[str] = None,
    before: Optional[str] = None,
    sender_phone_number: Optional[str] = None,
    chat_jid: Optional[str] = None,
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1
) -> List[Message]:
    """Get messages matching the specified criteria with optional context."""
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        
        # Build base query
        query_parts = ["SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type FROM messages"]
        query_parts.append("JOIN chats ON messages.chat_jid = chats.jid")
        where_clauses = []
        params = []
        
        # Add filters
        if after:
            try:
                after = datetime.fromisoformat(after)
            except ValueError:
                raise ValueError(f"Invalid date format for 'after': {after}. Please use ISO-8601 format.")
            
            where_clauses.append("messages.timestamp > ?")
            params.append(after)

        if before:
            try:
                before = datetime.fromisoformat(before)
            except ValueError:
                raise ValueError(f"Invalid date format for 'before': {before}. Please use ISO-8601 format.")
            
            where_clauses.append("messages.timestamp < ?")
            params.append(before)

        if sender_phone_number:
            where_clauses.append("messages.sender = ?")
            params.append(sender_phone_number)
            
        if chat_jid:
            all_jids = _resolve_jids(chat_jid)
            placeholders = ",".join("?" * len(all_jids))
            where_clauses.append(f"messages.chat_jid IN ({placeholders})")
            params.extend(all_jids)

        if query:
            where_clauses.append("LOWER(messages.content) LIKE LOWER(?)")
            params.append(f"%{query}%")

        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Add pagination
        offset = page * limit
        query_parts.append("ORDER BY messages.timestamp DESC")
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        messages = cursor.fetchall()
        
        result = []
        for msg in messages:
            message = Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            )
            result.append(message)

    except sqlite3.Error as e:
        print(f"Database error: {e}")
        result = []
    finally:
        if 'conn' in locals():
            conn.close()

    # ChatStorage.sqlite fallback: augment with WhatsApp Desktop native DB
    # Triggers when: no results, or newest message is older than 24h
    needs_fallback = not result
    if result and not needs_fallback:
        newest = max(_normalize_timestamp(msg.timestamp) for msg in result)
        age = datetime.now() - newest
        needs_fallback = age.total_seconds() > 86400  # 24 hours

    if needs_fallback and _chatstorage_available():
        parsed_after = datetime.fromisoformat(after) if isinstance(after, str) else after
        parsed_before = datetime.fromisoformat(before) if isinstance(before, str) else before
        cs_messages = _query_chatstorage_messages(
            after=parsed_after,
            before=parsed_before,
            chat_jid=chat_jid,
            query_text=query,
            limit=limit,
            page=page,
        )
        if cs_messages:
            result = _merge_messages(result, cs_messages)[:limit]

    if include_context and result:
        # Add context for each message
        messages_with_context = []
        for msg in result:
            try:
                context = get_message_context(msg.id, context_before, context_after)
                messages_with_context.extend(context.before)
                messages_with_context.append(context.message)
                messages_with_context.extend(context.after)
            except (ValueError, sqlite3.Error):
                # Message from ChatStorage won't have context in messages.db
                messages_with_context.append(msg)

        return format_messages_list(messages_with_context, show_chat_info=True)

    # Format and display messages without context
    return format_messages_list(result, show_chat_info=True)


def get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5
) -> MessageContext:
    """Get context around a specific message."""
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        
        # Get the target message first
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.chat_jid, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.id = ?
        """, (message_id,))
        msg_data = cursor.fetchone()
        
        if not msg_data:
            raise ValueError(f"Message with ID {message_id} not found")
            
        target_message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[8]
        )
        
        # Get messages before
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp < ?
            ORDER BY messages.timestamp DESC
            LIMIT ?
        """, (msg_data[7], msg_data[0], before))
        
        before_messages = []
        for msg in cursor.fetchall():
            before_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            ))
        
        # Get messages after
        cursor.execute("""
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp > ?
            ORDER BY messages.timestamp ASC
            LIMIT ?
        """, (msg_data[7], msg_data[0], after))
        
        after_messages = []
        for msg in cursor.fetchall():
            after_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7]
            ))
        
        return MessageContext(
            message=target_message,
            before=before_messages,
            after=after_messages
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def list_chats(
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active"
) -> List[Chat]:
    """Get chats matching the specified criteria."""
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        
        # Build base query
        query_parts = ["""
            SELECT 
                chats.jid,
                chats.name,
                chats.last_message_time,
                messages.content as last_message,
                messages.sender as last_sender,
                messages.is_from_me as last_is_from_me
            FROM chats
        """]
        
        if include_last_message:
            query_parts.append("""
                LEFT JOIN messages ON chats.jid = messages.chat_jid 
                AND chats.last_message_time = messages.timestamp
            """)
            
        where_clauses = []
        params = []
        
        if query:
            where_clauses.append("(LOWER(chats.name) LIKE LOWER(?) OR chats.jid LIKE ?)")
            params.extend([f"%{query}%", f"%{query}%"])
            
        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Add sorting
        order_by = "chats.last_message_time DESC" if sort_by == "last_active" else "chats.name"
        query_parts.append(f"ORDER BY {order_by}")
        
        # Add pagination
        offset = (page ) * limit
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)

    except sqlite3.Error as e:
        print(f"Database error: {e}")
        result = []
    finally:
        if 'conn' in locals():
            conn.close()

    # Deduplicate PN/LID chats that map to the same contact
    result = _deduplicate_chats_by_mapping(result)

    # ChatStorage fallback for chats
    if not result and _chatstorage_available():
        result = _query_chatstorage_chats(query_text=query, limit=limit, page=page)

    return result


def search_contacts(query: str) -> List[Contact]:
    """Search contacts by name or phone number."""
    try:
        conn = sqlite3.connect(get_messages_db_path())
        conn.create_function("normalize_search", 1, _normalize_search_text)
        cursor = conn.cursor()

        search_pattern = '%' + _normalize_search_text(query) + '%'

        cursor.execute("""
            SELECT DISTINCT 
                jid,
                name
            FROM chats
            WHERE 
                (normalize_search(name) LIKE ? OR normalize_search(jid) LIKE ?)
                AND jid NOT LIKE '%@g.us'
            ORDER BY name, jid
            LIMIT 50
        """, (search_pattern, search_pattern))
        
        contacts = cursor.fetchall()
        
        result = []
        for contact_data in contacts:
            contact = Contact(
                phone_number=contact_data[0].split('@')[0],
                name=contact_data[1],
                jid=contact_data[0]
            )
            result.append(contact)

    except sqlite3.Error as e:
        print(f"Database error: {e}")
        result = []
    finally:
        if 'conn' in locals():
            conn.close()

    # ChatStorage fallback for contacts
    if not result and _chatstorage_available():
        result = _query_chatstorage_contacts(query)

    return result


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> List[Chat]:
    """Get all chats involving the contact.
    
    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        
        all_jids = _resolve_jids(jid)
        placeholders = ",".join("?" * len(all_jids))
        cursor.execute(f"""
            SELECT DISTINCT
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            JOIN messages m ON c.jid = m.chat_jid
            WHERE m.sender IN ({placeholders}) OR c.jid IN ({placeholders})
            ORDER BY c.last_message_time DESC
            LIMIT ? OFFSET ?
        """, tuple(all_jids + all_jids + [limit, page * limit]))
        
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)
            
        return result
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_contact_groups(jid: str) -> List[Dict[str, Any]]:
    """Get all WhatsApp groups where both you and the contact are members.
    Uses live WhatsApp data (not just message history) so finds ALL common groups.

    Args:
        jid: The contact's JID (e.g., "40730883388@s.whatsapp.net") or phone number
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/get_contact_groups"
        payload = {"jid": jid}
        response = _http.post(url, json=payload)

        if response.status_code == 200:
            result = response.json()
            if result.get("success", False):
                return result.get("groups", [])
            else:
                print(f"Failed: {result.get('message', 'Unknown error')}")
                return []
        else:
            print(f"Error: HTTP {response.status_code} - {response.text}")
            return []
    except requests.RequestException as e:
        print(f"Request error: {str(e)}")
        return []
    except json.JSONDecodeError:
        print(f"Error parsing response: {response.text}")
        return []


# --- Group Info & Management ---

def get_group_info(jid: str, include_participants: bool = False, participant_limit: int = 50, participant_offset: int = 0) -> Dict[str, Any]:
    """Get group metadata with optional participant list."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/get_group_info"
        payload = {"jid": jid}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            if result.get("success") and "group" in result:
                group = result["group"]
                participants = group.get("participants", [])
                group["participant_count"] = len(participants)
                if not include_participants:
                    del group["participants"]
                else:
                    group["participants"] = participants[participant_offset:participant_offset + participant_limit]
            return result
        else:
            return {"success": False, "message": f"HTTP {response.status_code}: {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "message": f"Request error: {str(e)}"}


def get_group_invite_link(jid: str, reset: bool = False) -> Tuple[bool, str, str]:
    """Get or reset group invite link."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/get_group_invite_link"
        payload = {"jid": jid, "reset": reset}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", ""), result.get("link", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}", ""
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}", ""


def set_group_topic(jid: str, topic: str) -> Tuple[bool, str]:
    """Set group description/topic."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/set_group_topic"
        payload = {"jid": jid, "topic": topic}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def set_group_announce(jid: str, announce: bool) -> Tuple[bool, str]:
    """Toggle admin-only messaging for a group."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/set_group_announce"
        payload = {"jid": jid, "announce": announce}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def set_group_locked(jid: str, locked: bool) -> Tuple[bool, str]:
    """Toggle admin-only info editing for a group."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/set_group_locked"
        payload = {"jid": jid, "locked": locked}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def set_group_join_approval(jid: str, mode: bool) -> Tuple[bool, str]:
    """Toggle join approval mode for a group."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/set_group_join_approval"
        payload = {"jid": jid, "mode": mode}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def is_on_whatsapp(phones: List[str]) -> Dict[str, Any]:
    """Check if phone numbers are registered on WhatsApp."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/is_on_whatsapp"
        payload = {"phones": phones}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "message": f"HTTP {response.status_code}: {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "message": f"Request error: {str(e)}"}


# --- Message Operations ---

def send_reaction(chat_jid: str, sender_jid: str, message_id: str, reaction: str) -> Tuple[bool, str]:
    """Send a reaction to a message."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/send_reaction"
        payload = {"chat_jid": chat_jid, "sender_jid": sender_jid, "message_id": message_id, "reaction": reaction}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def edit_message(chat_jid: str, message_id: str, new_text: str) -> Tuple[bool, str]:
    """Edit a sent message."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/edit_message"
        payload = {"chat_jid": chat_jid, "message_id": message_id, "new_text": new_text}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def delete_message(chat_jid: str, sender_jid: str, message_id: str) -> Tuple[bool, str]:
    """Delete/revoke a message."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/delete_message"
        payload = {"chat_jid": chat_jid, "sender_jid": sender_jid, "message_id": message_id}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def mark_read(chat_jid: str, sender_jid: str, message_ids: List[str]) -> Tuple[bool, str]:
    """Mark messages as read."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/mark_read"
        payload = {"chat_jid": chat_jid, "sender_jid": sender_jid, "message_ids": message_ids}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def create_poll(chat_jid: str, question: str, options: List[str], max_selections: int = 1) -> Tuple[bool, str]:
    """Create a WhatsApp poll."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/create_poll"
        payload = {"chat_jid": chat_jid, "question": question, "options": options, "max_selections": max_selections}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def send_reply(chat_jid: str, quoted_message_id: str, quoted_sender_jid: str, message: str, quoted_content: str = "") -> Tuple[bool, str]:
    """Reply to a specific message."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/send_reply"
        payload = {
            "chat_jid": chat_jid,
            "quoted_message_id": quoted_message_id,
            "quoted_sender_jid": quoted_sender_jid,
            "message": message,
            "quoted_content": quoted_content,
        }
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


# --- Advanced ---

def send_presence(presence: str) -> Tuple[bool, str]:
    """Set online/offline presence."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/send_presence"
        payload = {"presence": presence}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def set_status_message(message: str) -> Tuple[bool, str]:
    """Change the 'About' status text."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/set_status_message"
        payload = {"message": message}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def create_newsletter(name: str, description: str = "") -> Dict[str, Any]:
    """Create a WhatsApp Channel/Newsletter."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/create_newsletter"
        payload = {"name": name, "description": description}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "message": f"HTTP {response.status_code}: {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "message": f"Request error: {str(e)}"}


def get_newsletters() -> Dict[str, Any]:
    """List subscribed newsletters/channels."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/get_newsletters"
        response = _http.post(url, json={})
        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "message": f"HTTP {response.status_code}: {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "message": f"Request error: {str(e)}"}


def newsletter_send(jid: str, message: str) -> Tuple[bool, str]:
    """Send a message to a newsletter channel."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/newsletter_send"
        payload = {"jid": jid, "message": message}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def send_status(message: str) -> Tuple[bool, str]:
    """Post to WhatsApp Status (stories, 24h)."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/send_status"
        payload = {"message": message}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


# --- Community ---

def link_group(parent_jid: str, child_jid: str) -> Tuple[bool, str]:
    """Link a group to a community."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/link_group"
        payload = {"parent_jid": parent_jid, "child_jid": child_jid}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def unlink_group(parent_jid: str, child_jid: str) -> Tuple[bool, str]:
    """Unlink a group from a community."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/unlink_group"
        payload = {"parent_jid": parent_jid, "child_jid": child_jid}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"HTTP {response.status_code}: {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def get_sub_groups(jid: str) -> Dict[str, Any]:
    """Get community sub-groups."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/get_sub_groups"
        payload = {"jid": jid}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "message": f"HTTP {response.status_code}: {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "message": f"Request error: {str(e)}"}


# --- SQL Analytics (direct SQLite, no Go bridge needed) ---

def get_group_activity_report(chat_jid: str, days: int = 30) -> Dict[str, Any]:
    """Message count, unique senders, messages/day for a group over N days."""
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        cursor.execute("""
            SELECT
                COUNT(*) as total_messages,
                COUNT(DISTINCT sender) as unique_senders,
                MIN(timestamp) as first_message,
                MAX(timestamp) as last_message
            FROM messages
            WHERE chat_jid = ? AND timestamp > datetime('now', ?)
        """, (chat_jid, f"-{days} days"))
        row = cursor.fetchone()
        if not row or row[0] == 0:
            return {"success": True, "chat_jid": chat_jid, "days": days, "total_messages": 0, "unique_senders": 0, "messages_per_day": 0.0}
        total = row[0]
        return {
            "success": True,
            "chat_jid": chat_jid,
            "days": days,
            "total_messages": total,
            "unique_senders": row[1],
            "first_message": row[2],
            "last_message": row[3],
            "messages_per_day": round(total / max(days, 1), 2),
        }
    except sqlite3.Error as e:
        return {"success": False, "message": f"Database error: {e}"}
    finally:
        if 'conn' in locals():
            conn.close()


def get_member_engagement(chat_jid: str, days: int = 30) -> Dict[str, Any]:
    """Per-member stats: message count, last active, classification.

    Classification criteria: very_active (50+ msgs), active (20+), moderate (5+), inactive (<5).
    """
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        cursor.execute("""
            SELECT
                sender,
                COUNT(*) as message_count,
                MAX(timestamp) as last_active
            FROM messages
            WHERE chat_jid = ? AND timestamp > datetime('now', ?)
            GROUP BY sender
            ORDER BY message_count DESC
        """, (chat_jid, f"-{days} days"))
        rows = cursor.fetchall()
        members = []
        total_messages = 0
        for row in rows:
            count = row[1]
            total_messages += count
            if count >= 50:
                classification = "very_active"
            elif count >= 20:
                classification = "active"
            elif count >= 5:
                classification = "moderate"
            else:
                classification = "inactive"
            name = get_sender_name(row[0])
            members.append({
                "sender": row[0],
                "name": name,
                "message_count": count,
                "last_active": row[2],
                "classification": classification,
            })
        return {"total_messages": total_messages, "unique_senders": len(members), "members": members}
    except sqlite3.Error as e:
        return [{"error": f"Database error: {e}"}]
    finally:
        if 'conn' in locals():
            conn.close()


def cross_group_search(query: str, chat_jid_pattern: Optional[str] = None, limit: int = 50, max_content_length: int = 200) -> List[Dict[str, Any]]:
    """Search messages across all groups or groups matching a pattern."""
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        if chat_jid_pattern:
            cursor.execute("""
                SELECT m.id, m.chat_jid, c.name, m.sender, m.content, m.timestamp, m.is_from_me
                FROM messages m
                JOIN chats c ON m.chat_jid = c.jid
                WHERE LOWER(m.content) LIKE LOWER(?) AND m.chat_jid LIKE ?
                ORDER BY m.timestamp DESC
                LIMIT ?
            """, (f"%{query}%", chat_jid_pattern, limit))
        else:
            cursor.execute("""
                SELECT m.id, m.chat_jid, c.name, m.sender, m.content, m.timestamp, m.is_from_me
                FROM messages m
                JOIN chats c ON m.chat_jid = c.jid
                WHERE LOWER(m.content) LIKE LOWER(?)
                ORDER BY m.timestamp DESC
                LIMIT ?
            """, (f"%{query}%", limit))
        rows = cursor.fetchall()
        result = []
        for row in rows:
            content = row[4] or ""
            if max_content_length and len(content) > max_content_length:
                content = content[:max_content_length] + "..."
            result.append({
                "message_id": row[0],
                "chat_jid": row[1],
                "chat_name": row[2],
                "sender": row[3],
                "content": content,
                "timestamp": row[5],
                "is_from_me": bool(row[6]),
            })
        return result
    except sqlite3.Error as e:
        return [{"error": f"Database error: {e}"}]
    finally:
        if 'conn' in locals():
            conn.close()


def get_participant_journey(jid: str, include_empty: bool = False) -> List[Dict[str, Any]]:
    """All groups + activity timeline for a contact."""
    groups = get_contact_groups(jid)
    result = []
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        for group in groups:
            group_jid = group.get("jid", "")
            cursor.execute("""
                SELECT COUNT(*), MIN(timestamp), MAX(timestamp)
                FROM messages
                WHERE chat_jid = ? AND sender LIKE ?
            """, (group_jid, f"%{jid.split('@')[0] if '@' in jid else jid}%"))
            row = cursor.fetchone()
            msg_count = row[0] if row else 0
            if not include_empty and msg_count == 0:
                continue
            result.append({
                "group_jid": group_jid,
                "group_name": group.get("name", ""),
                "message_count": msg_count,
                "first_message": row[1] if row else None,
                "last_message": row[2] if row else None,
            })
        return result
    except sqlite3.Error as e:
        return [{"error": f"Database error: {e}"}]
    finally:
        if 'conn' in locals():
            conn.close()


def broadcast_to_groups(group_jids: List[str], message: str, delay_seconds: int = 3) -> List[Dict[str, Any]]:
    """Send same message to multiple groups with delay between sends."""
    results = []
    for jid in group_jids:
        success, msg = send_message(jid, message)
        results.append({"jid": jid, "success": success, "message": msg})
        if jid != group_jids[-1]:
            time.sleep(delay_seconds)
    return results


def get_group_overlap(group_jids: List[str], include_members: bool = False) -> Dict[str, Any]:
    """Compare members across 2+ groups. Returns counts by default."""
    all_participants = {}
    group_names = {}
    for jid in group_jids:
        info = get_group_info(jid, include_participants=True, participant_limit=10000)
        if info.get("success") and info.get("group"):
            group_data = info["group"]
            group_names[jid] = group_data.get("name", jid)
            members = set()
            for p in group_data.get("participants", []):
                members.add(p.get("jid", ""))
            all_participants[jid] = members
        else:
            all_participants[jid] = set()
            group_names[jid] = jid

    if not all_participants:
        return {"success": False, "message": "Could not fetch group info"}

    # Find common members (in ALL groups)
    sets = list(all_participants.values())
    common = sets[0].copy() if sets else set()
    for s in sets[1:]:
        common &= s

    # Find unique per group
    unique_per_group = {}
    for jid, members in all_participants.items():
        others = set()
        for other_jid, other_members in all_participants.items():
            if other_jid != jid:
                others |= other_members
        unique_per_group[group_names[jid]] = list(members - others) if include_members else len(members - others)

    result = {
        "success": True,
        "groups_analyzed": len(group_jids),
        "common_count": len(common),
        "unique_per_group": unique_per_group,
    }
    if include_members:
        result["common_members"] = list(common)
    return result


def get_last_interaction(jid: str) -> str:
    """Get most recent message involving the contact."""
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        
        all_jids = _resolve_jids(jid)
        placeholders = ",".join("?" * len(all_jids))
        cursor.execute(f"""
            SELECT
                m.timestamp,
                m.sender,
                c.name,
                m.content,
                m.is_from_me,
                c.jid,
                m.id,
                m.media_type
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE m.sender IN ({placeholders}) OR c.jid IN ({placeholders})
            ORDER BY m.timestamp DESC
            LIMIT 1
        """, tuple(all_jids + all_jids))
        
        msg_data = cursor.fetchone()
        
        if not msg_data:
            return None
            
        message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[7]
        )
        
        return format_message(message)
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def get_chat(chat_jid: str, include_last_message: bool = True) -> Optional[Chat]:
    """Get chat metadata by JID."""
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        
        query = """
            SELECT 
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
        """
        
        if include_last_message:
            query += """
                LEFT JOIN messages m ON c.jid = m.chat_jid 
                AND c.last_message_time = m.timestamp
            """
            
        query += " WHERE c.jid = ?"
        
        cursor.execute(query, (chat_jid,))
        chat_data = cursor.fetchone()
        
        if not chat_data:
            return None
            
        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def get_direct_chat_by_contact(sender_phone_number: str) -> Optional[Chat]:
    """Get chat metadata by sender phone number."""
    try:
        conn = sqlite3.connect(get_messages_db_path())
        cursor = conn.cursor()
        
        cursor.execute("""
            SELECT 
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON c.jid = m.chat_jid 
                AND c.last_message_time = m.timestamp
            WHERE c.jid LIKE ? AND c.jid NOT LIKE '%@g.us'
            LIMIT 1
        """, (f"%{sender_phone_number}%",))
        
        chat_data = cursor.fetchone()
        
        if not chat_data:
            return None
            
        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()

# ── Pairing guidance (what the agent sees on connection/pair) ─────────────────
# Why this exists: on 23 Oct 2026 an agent asked for 6 codes in 15 minutes for the
# same number (each new code cancels the previous one), blamed a 2:40 expiry that was
# not the cause, and guessed an app-version problem. WhatsApp limits repeated linking
# attempts (threshold and duration undocumented), so the server spells out the rules.

# Why this exists: on 3 Nov 2026 an agent showed a colleague the QR and ended its turn; her next
# message asked for an email, the agent did the email and nobody ever checked the link. She stayed
# unlinked for 6 weeks. The agent cannot wait for the scan in the same turn (the image only reaches
# the user in the final message), so the follow-up rides on the next turn, whatever it is about.
PAIRING_FOLLOW_UP = (
    "Linking is not finished when the QR or code is on screen. End that reply by asking the user to "
    "write \"gata\" (done) or what the phone shows. In your NEXT turn in this conversation, whatever "
    "the user asks (even something unrelated, like an email), first call connection status once and "
    "tell them in one line whether WhatsApp is linked; if it is not, say what the status hint says and "
    "the next step; then do what they asked. Do not create a new QR or code unless they want to try "
    "again. If status cannot be read, say the result is unknown, not that it failed."
)

PAIR_PHONE_STEPS = (
    "On the phone: WhatsApp > Settings > Linked devices > Link a device > "
    "\"Link with phone number instead\", then type the code."
)

PAIR_GUIDANCE = (
    "If the user is at a screen (e.g. a laptop next to the phone), action='qr' is the recommended way to link; "
    "codes are for when they have no screen at hand. "
    "Show this code to the user once, with the phone steps. "
    "If they mistyped it or need to see it again, show them this SAME code again (it is in this "
    "response); do not call pair for that. Call pair again only for a different number, or after "
    "this code failed. A new code cancels the previous one: a repeated pair call for the same number "
    "returns the same code (reused=true) only for about 2 minutes, after that it issues a NEW one. "
    "If the phone says \"Couldn't link device\", it is not the user's fault: do not promise more time "
    "and do not guess the cause (version, timing). "
    "If the phone said \"Couldn't link device\" and connection status shows pairing.phone_reached_bridge = true (on older bridges: pairing.last_event \"notification received\"), the phone reached this bridge and was still refused: do not ask for a second code, use action='qr' instead. "
    "After 2 failed codes in a row, stop: ask the user to check that WhatsApp is up to date and that "
    "the phone does not already have 4 linked devices, and suggest a pause of a few hours before the "
    "next try (WhatsApp may block linking for a while after repeated attempts). If it still fails after the pause, tell them to "
    "contact whoever set up this agent, with the times of the attempts. "
    + PAIRING_FOLLOW_UP
)

# Old bridges (before the reuse contract) issue a NEW code on every pair call.
PAIR_GUIDANCE_OLD_BRIDGE = (
    "Show this code to the user once, with the phone steps. "
    "This bridge cannot hand out the same code twice: calling pair again issues a NEW code and "
    "cancels this one. If they mistyped it, show this same code again instead of calling pair. "
    "If the phone says \"Couldn't link device\", it is not the user's fault: do not promise more time "
    "and do not guess the cause (version, timing). "
    "After 2 failed codes in a row, stop: ask the user to check that WhatsApp is up to date and that "
    "the phone does not already have 4 linked devices, and suggest a pause of a few hours before the "
    "next try (WhatsApp may block linking for a while after repeated attempts). If it still fails after the pause, tell them to "
    "contact whoever set up this agent, with the times of the attempts. "
    + PAIRING_FOLLOW_UP
)

PAIR_STOP_WARNING = (
    "STOP: this is new code number {n} for this number in the last hour (counted in this agent session), so the earlier ones failed "
    "or were replaced. Do not request another code now. Ask the user to check that WhatsApp is up to "
    "date and that the phone has fewer than 4 linked devices, then wait a few hours before trying again."
)

# Timestamps of NEW codes (reused=false) per phone, kept for the life of this MCP process.
_PAIR_WINDOW_SEC = 3600
_PAIR_WARN_AT = 3
_new_codes_by_phone: Dict[str, List[float]] = {}


def _digits(phone: str) -> str:
    return "".join(ch for ch in str(phone) if ch.isdigit())


def _record_new_code(phone: str, now: Optional[float] = None) -> int:
    """Remember a newly issued code for this phone; return how many in the last hour."""
    now = time.time() if now is None else now
    key = _digits(phone)
    recent = [t for t in _new_codes_by_phone.get(key, []) if now - t < _PAIR_WINDOW_SEC]
    recent.append(now)
    _new_codes_by_phone[key] = recent
    return len(recent)


def _shape_pair_response(raw: Any, phone: str) -> Dict[str, Any]:
    """Turn the bridge's /api/pair answer into what the agent sees.

    New bridges send code, reused, age_sec, expires_in_sec, message. Old bridges send
    code + a fixed expires_in_sec (150) + instructions; that fixed value is dropped,
    because it is the local whatsmeow timer, not the code's real lifetime.
    """
    if not isinstance(raw, dict):
        return {"success": False, "message": f"Unexpected bridge response: {raw!r}"[:300]}

    if not raw.get("success"):
        out = {"success": False, "message": raw.get("message") or "pairing failed (no message from bridge)"}
        msg = str(out["message"]).lower()
        if "already linked" in msg:
            out["next_step"] = "Already linked: run connection status; nothing to pair."
        elif "restarting" in msg:
            out["next_step"] = "Wait about a minute, then call pair once more with the same number."
        else:
            out["next_step"] = (
                "Do not retry in a loop. Run connection status once and tell the user plainly what it says."
            )
        return out

    new_bridge = "reused" in raw
    out: Dict[str, Any] = {"success": True, "code": raw.get("code")}
    if new_bridge:
        reused = bool(raw.get("reused"))
        out["reused"] = reused
        if raw.get("age_sec") is not None:
            out["age_sec"] = raw.get("age_sec")
        if raw.get("expires_in_sec") is not None:
            out["expires_in_sec"] = raw.get("expires_in_sec")
            out["expires_note"] = "estimate from the bridge, not a guarantee"
        out["guidance"] = PAIR_GUIDANCE
    else:
        reused = False
        out["expires_in_sec"] = None
        out["expires_note"] = "unknown (old bridge)"
        out["guidance"] = PAIR_GUIDANCE_OLD_BRIDGE
    if raw.get("message"):
        out["message"] = raw.get("message")
    out["phone_steps"] = PAIR_PHONE_STEPS

    if not reused:
        n = _record_new_code(phone)
        out["new_codes_last_hour"] = n
        if n >= _PAIR_WARN_AT:
            out["warning"] = PAIR_STOP_WARNING.format(n=n)
        elif _phone_reached_bridge:
            out["warning"] = QR_SWITCH_WARNING
    return out


# ── QR linking (action="qr") ──────────────────────────────────────────────────
# Added after a code link failed at the very last step (phone reached the bridge,
# companion_finish sent, phone said "Couldn't link device"); same symptom is reported
# for code linking on unofficial clients where QR works (Baileys #2832).

QR_PHONE_STEPS = (
    "On the phone: WhatsApp > Settings > Linked devices > Link a device, then point the camera "
    "at the QR code on the screen. Do NOT choose \"Link with phone number instead\"."
)

QR_GUIDANCE = (
    "The QR must be on a DIFFERENT screen than the phone that scans it. Before you call qr, ask the "
    "user where they are reading this conversation. If it is on the phone (or they have no T3 app on a "
    "computer), tell them to open this conversation on a laptop or computer at https://app.t3.codes/ "
    "and log in with their T3 password (never write a password yourself, just say \"your T3 password\"), "
    "then scan the QR that appears there with the phone. Call qr only after they confirm they see the "
    "conversation on the big screen. "
    "Put the QR image in your reply as markdown with the absolute path: ![QR](<image_path>). "
    "Never paste the QR as text: it contains linking keys and conversations are kept. If the user "
    "cannot see the image, check they are in T3 (desktop app or https://app.t3.codes/) and call qr again. "
    "Give them the phone steps (scan the QR; not the phone-number option). "
    "The QR changes: the first one lasts about 60 s, the next ones about 20 s. If they did not "
    "manage in time, call action='qr' again and show the new image: that is safe, unlike pairing "
    "codes it breaks nothing and does not use up code attempts. "
    "After they write that they scanned, check connection status a few times, about 10 s apart, for at "
    "most a minute, then tell them the result: linked, not linked (with the status hint), or unknown. "
    "If the phone says \"Can't link new devices right now\", WhatsApp is not allowing a new link on that "
    "account for now: it is not the user's fault; offer to try again later (hours, sometimes only the next day), once, not in a loop. "
    "A QR replaces any pairing code that was active. "
    + PAIRING_FOLLOW_UP
)

QR_OLD_BRIDGE_MESSAGE = (
    "This bridge has no QR linking (it predates /api/qr). Use connection action='pair' with the "
    "user's number instead, following the pair guidance."
)

QR_SWITCH_WARNING = (
    "Earlier in this session the phone reached this bridge with a code and the link still failed. "
    "Do not try another code: use connection action='qr' instead."
)

# Set when a status in this MCP process showed that the phone reached the bridge with a code.
_phone_reached_bridge = False


def _pairing_reached_bridge(pairing: Any) -> bool:
    """Did the phone reach this bridge with a code? New bridges say so in
    pairing.phone_reached_bridge; older ones (23 Oct morning) only in last_event."""
    if not isinstance(pairing, dict):
        return False
    if "phone_reached_bridge" in pairing:
        return bool(pairing.get("phone_reached_bridge"))
    # Exact match: "passkey notification received" is a different event and proves nothing about a code.
    return str(pairing.get("last_event") or "").strip() == "notification received"


def _note_pairing_event(status: Dict[str, Any]) -> None:
    global _phone_reached_bridge
    if _pairing_reached_bridge(status.get("pairing")):
        _phone_reached_bridge = True


def qr() -> Dict[str, Any]:
    """Ask the bridge for the current login QR (image file + text form)."""
    try:
        response = _http.post(f"{WHATSAPP_API_BASE_URL}/qr", timeout=60)
        if response.status_code == 404:
            return {"success": False, "qr_supported": False, "message": QR_OLD_BRIDGE_MESSAGE}
        raw = response.json()
    except ValueError:
        return {"success": False, "message": f"Unexpected bridge response (HTTP {response.status_code})"}
    except requests.RequestException as e:
        return {"success": False, "message": f"Bridge unreachable: {e}",
                "next_step": "Wait about a minute, then run connection status once."}
    if not isinstance(raw, dict):
        return {"success": False, "message": f"Unexpected bridge response: {raw!r}"[:300]}
    if not raw.get("success"):
        out = {"success": False, "message": raw.get("message") or "QR failed (no message from bridge)"}
        msg = str(out["message"]).lower()
        if "already linked" in msg:
            out["next_step"] = "Already linked: run connection status; nothing to link."
        elif "restarting" in msg:
            out["next_step"] = "Wait about a minute, then call qr once more."
        else:
            out["next_step"] = "Do not retry in a loop. Run connection status once and tell the user plainly what it says."
        return out
    out: Dict[str, Any] = {"success": True}
    # text_qr and qr are left out on purpose: the QR string carries linking keys, and whatever a tool
    # returns is stored in the conversation, which other accounts on the mini can read (D9).
    for key in ("image_path", "expires_in_sec", "refs_left", "message"):
        if raw.get(key) is not None:
            out[key] = raw.get(key)
    if not out.get("image_path"):
        return {"success": False, "message": "The bridge could not write the QR image.",
                "next_step": "Call qr once more; if there is still no image, use pair (code) instead."}
    out["markdown"] = f"![QR]({out['image_path']})"
    out["guidance"] = QR_GUIDANCE
    out["phone_steps"] = QR_PHONE_STEPS
    return out


_ASK_PHONE = (
    "Ask the user what the phone showed. If it said \"Can't link new devices right now\", WhatsApp is "
    "not allowing a new link on that account for now: try again later (hours, sometimes only the next day), once, not in a loop."
)


def _ago(pairing: Dict[str, Any]) -> str:
    age = pairing.get("last_event_age_sec")
    if isinstance(age, (int, float)) and age >= 60:
        return f" about {int(age) // 60} min ago"
    return ""


def _pairing_outcome_hint(pairing: Dict[str, Any], include_closed_window: bool = True) -> Optional[str]:
    """What the last linking attempt ended in, in words the agent can pass on.

    Only what pairing.go actually records in last_event; the wording stays within what that
    proves (a closed socket does not prove an expired or a refused QR). Raw event text is not
    copied into the hint."""
    ev = str(pairing.get("last_event") or "").lower()
    if not ev:
        return None
    ago = _ago(pairing)
    # Only the passkey events that end the attempt; "passkey notification received" is just a message
    # and an automatic confirmation can still succeed after it (pairing.go PairPasskeyConfirmation).
    stopped = ("client outdated", "temporary ban", "connect failure", "passkey required",
               "passkey confirmation required", "passkey confirmation failed", "passkey error")
    if any(k in ev for k in stopped):
        return (
            f"The last linking attempt{ago} was stopped by WhatsApp or by this bridge, not by the user. "
            "The user cannot fix it: tell them plainly and send them to whoever set up this agent, with "
            "the time of the attempt. Do not retry in a loop."
        )
    if ev.startswith("pair error"):
        return (
            f"The last linking attempt{ago} hit an error at the last step; status does not say why and it "
            "is not the user's fault. " + _ASK_PHONE + " One new try with action='qr' is fine; if it fails "
            "again, send them to whoever set up this agent, with the times."
        )
    if "qr scanned without multidevice" in ev:
        return "The QR was scanned by a WhatsApp without linked-devices support: the user should update WhatsApp, then try qr again."
    if ev == "pair success":
        return (
            "The bridge saw a successful link, but status does not show the device as linked. Check status "
            "once more; if logged_in is still false, tell the user the result is unclear. Do not call reconnect."
        )
    if include_closed_window and (ev.startswith("login socket closed by server")
                                  or ev.startswith("login socket lost") or ev == "logged out"
                                  or ev.startswith("login socket closed by bridge (logged out)")):
        return (f"The linking window closed{ago} without a link. Status cannot tell whether the QR was scanned, "
                "expired or was refused, so do not say which. " + _ASK_PHONE)
    return None


def _status_hint(status: Dict[str, Any]) -> Optional[str]:
    if status.get("logged_in"):
        return None
    pairing = status.get("pairing")
    if isinstance(pairing, dict):
        # An explicit problem wins over everything else, even while a QR is on screen (the bridge
        # keeps state=qr_shown after a passkey request or a scan without multi-device).
        explicit = _pairing_outcome_hint(pairing, include_closed_window=False)
        if explicit:
            return explicit
        if pairing.get("state") == "qr_shown":
            return (
                "A QR is on screen. Wait for the user to scan it and check status again; if it expired "
                "(qr_expires_in_sec near 0) call qr again, that is safe."
            )
        # A plain closed window does not beat the code-to-QR advice below: after a code that
        # reached the bridge, the next step is still QR.
        if not _pairing_reached_bridge(pairing):
            closed = _pairing_outcome_hint(pairing)
            if closed:
                return closed
        if _pairing_reached_bridge(pairing):
            return (
                "The phone reached this bridge with the code. If the phone then said \"Couldn't link device\", "
                "do not ask for another code: use action='qr'."
            )
        if pairing.get("state") == "code_issued":
            return (
                "A pairing code is already active. If the user needs it again, show the code you already gave "
                "them; do not call pair just to see it (after about 2 minutes pair issues a NEW code and "
                "cancels the old one)."
            )
    return (
        "Not linked. To link: if the user is at a screen, use action='qr' (recommended); otherwise ask "
        "their number and call pair once (see the pair guidance)."
    )


_UNKNOWN_HINT = (
    "The bridge could not be read, so the link state is UNKNOWN: do not tell the user that linking failed "
    "and do not start a new QR or code. Wait about a minute and check status once more."
)


# Note: ValueError is caught BEFORE RequestException on purpose - requests' JSONDecodeError
# subclasses both, so a non-JSON answer would otherwise read as "Bridge unreachable".
def connection_status() -> Dict[str, Any]:
    try:
        response = _http.get(f"{WHATSAPP_API_BASE_URL}/status", timeout=5)
        if response.status_code != 200:
            return {"connected": False, "logged_in": False, "error": f"HTTP {response.status_code}", "hint": _UNKNOWN_HINT}
        data = response.json()
    except ValueError:
        return {"connected": False, "logged_in": False, "error": "Unexpected bridge response (not JSON)", "hint": _UNKNOWN_HINT}
    except requests.RequestException as e:
        return {"connected": False, "logged_in": False, "error": f"Bridge unreachable: {e}", "hint": _UNKNOWN_HINT}
    if not isinstance(data, dict):
        return {"connected": False, "logged_in": False, "error": "Unexpected bridge response", "hint": _UNKNOWN_HINT}
    # The "pairing" object (new bridges, only while not linked) is passed through as is.
    _note_pairing_event(data)
    hint = _status_hint(data)
    if hint:
        data["hint"] = hint
    return data


def reconnect() -> Dict[str, Any]:
    try:
        response = _http.post(f"{WHATSAPP_API_BASE_URL}/reconnect", timeout=15)
        data = response.json()
    except ValueError:
        return {"success": False, "message": "Unexpected bridge response (not JSON)"}
    except requests.RequestException as e:
        return {"success": False, "message": f"Bridge unreachable: {e}"}
    if not isinstance(data, dict):
        return {"success": False, "message": "Unexpected bridge response"}
    if not data.get("success"):
        msg = str(data.get("message", "")).lower()
        unlinked = "not logged in" in msg
        if not unlinked:
            status = connection_status()
            unlinked = status.get("logged_in") is False and "error" not in status
        if unlinked:
            return {
                "success": False,
                "message": "This device is not linked to WhatsApp (logged_in=false), so there is nothing to "
                "reconnect. Link again with connection action='qr' (user at a screen) or action='pair' once.",
            }
    return data


def pair(phone: str) -> Dict[str, Any]:
    """Ask the bridge for a pairing code (link by phone number instead of QR)."""
    try:
        response = _http.post(f"{WHATSAPP_API_BASE_URL}/pair", json={"phone": phone}, timeout=60)
        raw = response.json()
    except ValueError:
        return {"success": False, "message": f"Unexpected bridge response (HTTP {response.status_code})"}
    except requests.RequestException as e:
        return {"success": False, "message": f"Bridge unreachable: {e}",
                "next_step": "Wait about a minute, then run connection status once."}
    return _shape_pair_response(raw, phone)


def send_message(recipient: str, message: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "message": message,
        }
        
        response = _http.post(url, json=payload)
        
        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
            
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def send_file(recipient: str, media_path: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        if not media_path:
            return False, "Media path must be provided"
        
        if not os.path.isfile(media_path):
            return False, f"Media file not found: {media_path}"
        
        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "media_path": media_path
        }
        
        response = _http.post(url, json=payload)
        
        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
            
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def send_audio_message(recipient: str, media_path: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        if not media_path:
            return False, "Media path must be provided"
        
        if not os.path.isfile(media_path):
            return False, f"Media file not found: {media_path}"

        if not media_path.endswith(".ogg"):
            try:
                media_path = audio.convert_to_opus_ogg_temp(media_path)
            except Exception as e:
                return False, f"Error converting file to opus ogg. You likely need to install ffmpeg: {str(e)}"
        
        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "media_path": media_path
        }
        
        response = _http.post(url, json=payload)
        
        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
            
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def download_media(message_id: str, chat_jid: str) -> Optional[str]:
    """Download media from a message and return the local file path.
    
    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message
    
    Returns:
        The local file path if download was successful, None otherwise
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/download"
        payload = {
            "message_id": message_id,
            "chat_jid": chat_jid
        }
        
        response = _http.post(url, json=payload)
        
        if response.status_code == 200:
            result = response.json()
            if result.get("success", False):
                path = result.get("path")
                print(f"Media downloaded successfully: {path}")
                return path
            else:
                print(f"Download failed: {result.get('message', 'Unknown error')}")
                return None
        else:
            print(f"Error: HTTP {response.status_code} - {response.text}")
            return None
            
    except requests.RequestException as e:
        print(f"Request error: {str(e)}")
        return None
    except json.JSONDecodeError:
        print(f"Error parsing response: {response.text}")
        return None
    except Exception as e:
        print(f"Unexpected error: {str(e)}")
        return None


def create_group(name: str, participants: List[str]) -> Tuple[bool, str, Optional[str]]:
    """Create a new WhatsApp group."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/create_group"
        payload = {"name": name, "participants": participants}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", ""), result.get("jid")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}", None
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}", None
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}", None


def join_group_with_link(invite: str) -> Tuple[bool, str, Optional[str]]:
    """Join a WhatsApp group via invite link."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/join_group"
        payload = {"invite": invite}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", ""), result.get("jid")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}", None
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}", None
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}", None


def leave_group(jid: str) -> Tuple[bool, str]:
    """Leave a WhatsApp group."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/leave_group"
        payload = {"jid": jid}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"


def update_group_participants(jid: str, action: str, participants: List[str]) -> Tuple[bool, str]:
    """Manage participants in a WhatsApp group."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/update_group_participants"
        payload = {"jid": jid, "action": action, "participants": participants}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"


def set_group_name(jid: str, name: str) -> Tuple[bool, str]:
    """Set WhatsApp group name."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/set_group_name"
        payload = {"jid": jid, "name": name}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"


def set_group_photo(jid: str, image_path: str) -> Tuple[bool, str]:
    """Set WhatsApp group photo."""
    try:
        url = f"{WHATSAPP_API_BASE_URL}/set_group_photo"
        payload = {"jid": jid, "image_path": image_path}
        response = _http.post(url, json=payload)
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
