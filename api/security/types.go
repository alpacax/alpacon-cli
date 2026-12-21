package security

const (
	FileACLActionUpload   = "upload"
	FileACLActionDownload = "download"
	FileACLActionAll      = "*"
)

type CommandACLRequest struct {
	Token     string `json:"token"`
	Command   string `json:"command"`
	Username  string `json:"username,omitempty"`
	Groupname string `json:"groupname,omitempty"`
}

type CommandACLResponse struct {
	SyntaxHint string `json:"syntax_hint,omitempty" table:"-"`
	ID         string `json:"id"         table:"ID"`
	TokenName  string `json:"token_name" table:"Token"`
	Command    string `json:"command"    table:"Command"`
	Username   string `json:"username"   table:"Username"`
	Groupname  string `json:"groupname"  table:"Groupname"`
}

type ServerACLRequest struct {
	Token  string `json:"token"`
	Server string `json:"server"` // server UUID
}

type ServerACLBulkRequest struct {
	Token   string   `json:"token"`
	Servers []string `json:"servers"` // server UUIDs
}

type serverACLServer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type serverACLResponse struct {
	ID        string          `json:"id"`
	Token     string          `json:"token"`
	TokenName string          `json:"token_name"`
	Server    serverACLServer `json:"server"`
}

// ServerACLAttributes is the flat projection used for table output.
type ServerACLAttributes struct {
	ID         string `json:"id"          table:"ID"`
	TokenName  string `json:"token_name"  table:"Token"`
	ServerName string `json:"server_name" table:"Server"`
}

type FileACLRequest struct {
	Token     string `json:"token"`
	Path      string `json:"path"`
	Action    string `json:"action"`
	Username  string `json:"username,omitempty"`
	Groupname string `json:"groupname,omitempty"`
}

type FileACLResponse struct {
	ID        string `json:"id"         table:"ID"`
	TokenName string `json:"token_name" table:"Token"`
	Path      string `json:"path"       table:"Path"`
	Action    string `json:"action"     table:"Action"`
	Username  string `json:"username"   table:"Username"`
	Groupname string `json:"groupname"  table:"Groupname"`
}
