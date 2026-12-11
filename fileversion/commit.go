package fileversion

// A caller stages immutable object files and encodes a candidate record before
// taking the project lock. A stale allocation is rejected by index.prepare.
type stagedObject struct {
	tmp         string
	stored, raw int64 // stored includes the header
}
type preparedRecord struct {
	record
	frame []byte
}

func prepareRecord(r record) (preparedRecord, error) {
	body, err := encodeCanonical(r)
	if err != nil {
		return preparedRecord{}, err
	}
	frame, err := encodeFrame(body)
	return preparedRecord{r, frame}, err
}

// planPublication runs under the project lock. Equal-sized candidates cannot
// change usage whether they repair or deduplicate. For other known hashes,
// distinguish verified reuse from replacement before publishing anything.
func (s *Store) planPublication(objects map[Hash]stagedObject) ([]Hash, int64, error) {
	var shrinking, rest []Hash
	var added int64
	for h, obj := range objects {
		if obj.raw > s.info.maxBlob {
			return nil, 0, ErrBlobTooLarge
		}
		old, known := s.known[h]
		delta := obj.stored - old
		if known && delta != 0 && s.info.quota != -1 {
			corrupt, err := s.verifyReusableObject(s.objectPath(h), h)
			if !corrupt {
				if err != nil {
					return nil, 0, err
				}
				delta = 0
			}
		}
		added += delta
		// Realize any credited shrinkage before spending it, even if a later
		// publish fails and leaves unreferenced objects behind.
		if delta < 0 {
			shrinking = append(shrinking, h)
		} else {
			rest = append(rest, h)
		}
	}
	return append(shrinking, rest...), added, nil
}

// commitRecord requires withProject. On a receipt hit neither the candidate
// allocation nor its source objects need to exist. The caller owns unused temps.
func (s *Store) commitRecord(r preparedRecord, recheck func() error, objects map[Hash]stagedObject) (receipt, error) {
	s.invalidateTail()
	idx := s.idx
	if prior, err := idx.lookupReceipt(r.Op, r.Step, r.Kind, r.Ask); prior.seq != 0 || err != nil {
		return prior, err
	}
	if recheck != nil {
		if err := recheck(); err != nil {
			return receipt{}, err
		}
	}
	update, err := idx.prepare(r.record)
	if err != nil {
		return receipt{}, err
	}
	order, added, err := s.planPublication(objects)
	if err != nil {
		return receipt{}, err
	}
	if r.Kind == kindNode {
		if err := s.admit(added); err != nil {
			return receipt{}, err
		}
	}
	for _, h := range order {
		obj := objects[h]
		if err := s.publishObject(obj.tmp, h); err != nil {
			return receipt{}, err
		}
		st, err := s.fs.Stat(s.objectPath(h))
		if err != nil {
			return receipt{}, err
		}
		s.total += st.Size() - s.known[h]
		s.known[h] = st.Size()
	}
	end, err := s.appendFrame(r.frame)
	if err != nil {
		return receipt{}, err
	}
	update()
	if r.Kind == kindNode || r.Kind == kindDelete {
		s.live = -1
	}
	if err := s.stampTail(end); err != nil {
		return receipt{}, s.stop(err)
	}
	return idx.lookupReceipt(r.Op, r.Step, r.Kind, r.Ask)
}
