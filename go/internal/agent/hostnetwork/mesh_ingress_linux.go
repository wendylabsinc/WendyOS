package hostnetwork

// Older agents remove rules with MeshInternetMarker from INPUT before
// starting carriers. Tag the jump so a downgrade detaches the whole chain
// even after SIGKILL. Only localmesh owns the chain and its live jump.
const (
	MeshInternetMarker = "wendy-mesh-internet"
	MeshIngressChain   = "WENDY-MESH-IN"
)
