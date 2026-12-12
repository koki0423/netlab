package experiment

import (
	"database/sql"
	"errors"
	"github.com/google/uuid"
)

// TopologyPeer is an operator-supplied annotation, not observed connectivity.
type TopologyPeer struct {
	ID          string `json:"id"`
	InterfaceID string `json:"interface_id"`
	Name        string `json:"name"`
	Address     string `json:"address"`
	Note        string `json:"note"`
	Revision    int64  `json:"revision"`
}

func (s *Store) TopologyPeers() ([]TopologyPeer, error) {
	rows, err := s.read.Query(`SELECT id,interface_id,name,address,note,revision FROM topology_peers ORDER BY name,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	peers := []TopologyPeer{}
	for rows.Next() {
		var p TopologyPeer
		if err = rows.Scan(&p.ID, &p.InterfaceID, &p.Name, &p.Address, &p.Note, &p.Revision); err != nil {
			return nil, err
		}
		peers = append(peers, p)
	}
	return peers, rows.Err()
}

func (s *Store) CreateTopologyPeer(p TopologyPeer) (TopologyPeer, error) {
	if err := s.capacityOK(); err != nil {
		return TopologyPeer{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return TopologyPeer{}, err
	}
	defer tx.Rollback()
	var count int
	if err = tx.QueryRow(`SELECT count(*) FROM topology_peers`).Scan(&count); err != nil {
		return TopologyPeer{}, err
	}
	if count >= 500 {
		return TopologyPeer{}, ErrCapacity
	}
	p.ID = uuid.NewString()
	p.Revision = 1
	if _, err = tx.Exec(`INSERT INTO topology_peers(id,interface_id,name,address,note,revision) VALUES(?,?,?,?,?,?)`, p.ID, p.InterfaceID, p.Name, p.Address, p.Note, p.Revision); err != nil {
		return TopologyPeer{}, err
	}
	if err = tx.Commit(); err != nil {
		return TopologyPeer{}, err
	}
	return p, nil
}

func (s *Store) UpdateTopologyPeer(id string, p TopologyPeer) (TopologyPeer, error) {
	if err := s.capacityOK(); err != nil {
		return TopologyPeer{}, err
	}
	result, err := s.db.Exec(`UPDATE topology_peers SET interface_id=?,name=?,address=?,note=?,revision=revision+1 WHERE id=? AND revision=?`, p.InterfaceID, p.Name, p.Address, p.Note, id, p.Revision)
	if err != nil {
		return TopologyPeer{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return TopologyPeer{}, err
	}
	if n == 0 {
		return TopologyPeer{}, s.topologyPeerMissingOrConflict(id)
	}
	p.ID = id
	p.Revision++
	return p, nil
}

func (s *Store) DeleteTopologyPeer(id string, revision int64) error {
	result, err := s.db.Exec(`DELETE FROM topology_peers WHERE id=? AND revision=?`, id, revision)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return s.topologyPeerMissingOrConflict(id)
	}
	return nil
}

func (s *Store) topologyPeerMissingOrConflict(id string) error {
	var present int
	err := s.read.QueryRow(`SELECT 1 FROM topology_peers WHERE id=?`, id).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return ErrConflict
}
