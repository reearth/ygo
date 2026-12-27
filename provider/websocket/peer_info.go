package websocket

// PeerInfo is passed to Server.OnPeerJoin and Server.OnPeerLeave. Fields may
// be added in future versions.
type PeerInfo struct {
	// Room is the room name the peer connected to.
	Room string
	// Origin is the peer, as PeerUpdateInfo.Origin and PeerSendInfo.Origin
	// name it. It is the same value in both hooks and unique to the connection.
	Origin any
	// Identity is the ConnectionConfig.Identity of the connection. A token
	// accepted in-band replaces it, so OnPeerJoin gets the one from
	// Server.Authorize and OnPeerLeave the one in force when the peer left.
	Identity any
}

// info must run on the goroutine that owns p.identity: ServeHTTP's.
func (p *peer) info() PeerInfo {
	return PeerInfo{Room: p.roomName, Origin: p, Identity: p.identity}
}
