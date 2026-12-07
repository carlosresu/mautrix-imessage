package bluebubbles

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sahilm/fuzzy"

	"go.mau.fi/mautrix-imessage/imessage"
)

func (bb *blueBubbles) contactRefreshLoop() {
	interval := bb.contactRefreshInterval
	if interval <= 0 {
		interval = defaultContactRefreshInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-bb.context().Done():
			return
		case <-ticker.C:
			if err := bb.RefreshContactList(); err != nil {
				bb.log.Warn().Err(err).Msg("Failed to periodically refresh contacts from BlueBubbles")
				continue
			}
			if bb.context().Err() != nil {
				return
			}
			bb.bridge.OnContactsRefreshed()
		}
	}
}

func (bb *blueBubbles) matchHandleToContact(address string) *Contact {
	bb.contactsLock.RLock()
	defer bb.contactsLock.RUnlock()

	type suffixCandidate struct {
		contact       Contact
		matchedNumber string
	}

	var (
		exactDB    *Contact
		exactOther *Contact
		suffixDB   []suffixCandidate
		suffixAPI  []suffixCandidate
	)

	isEmail := strings.Contains(address, "@")
	trimmedEmail := strings.TrimSpace(address)
	numericAddress := numericOnly(address)

	for _, c := range bb.contacts {
		exactMatch := false
		var suffixMatchedNumber string

		if isEmail {
			for _, e := range c.Emails {
				if strings.EqualFold(strings.TrimSpace(e.Address), trimmedEmail) {
					exactMatch = true
					break
				}
			}
		} else if numericAddress != "" {
			for _, p := range c.PhoneNumbers {
				numericPhone := numericOnly(p.Address)
				if numericPhone == "" {
					continue
				}
				if numericPhone == numericAddress {
					exactMatch = true
					break
				}
				if len(numericPhone) >= 7 && len(numericPhone) <= 15 && strings.HasSuffix(numericAddress, numericPhone) {
					if suffixMatchedNumber == "" {
						suffixMatchedNumber = numericPhone
					}
					continue
				}
				// Require at least 10 digits on the incoming address for reverse suffix matching
				// so SMS short codes (e.g. 262966) don't falsely match contacts' phone numbers.
				if len(numericAddress) >= 10 && len(numericAddress) <= 15 && strings.HasSuffix(numericPhone, numericAddress) {
					if suffixMatchedNumber == "" {
						suffixMatchedNumber = numericPhone
					}
				}
			}
		}

		if exactMatch {
			if c.SourceType == "db" {
				copied := c
				exactDB = &copied
				return exactDB
			}
			if exactOther == nil {
				copied := c
				exactOther = &copied
			}
			continue
		}

		if suffixMatchedNumber != "" {
			cand := suffixCandidate{contact: c, matchedNumber: suffixMatchedNumber}
			if c.SourceType == "db" {
				suffixDB = append(suffixDB, cand)
			} else {
				suffixAPI = append(suffixAPI, cand)
			}
		}
	}

	// Exact matches across all sources always beat suffix matches; "db" breaks ties
	// between exact matches (handled via immediate return above).
	if exactOther != nil {
		return exactOther
	}

	// Suffix-only fallback: leave ambiguous suffixes unresolved so contact order
	// cannot pick the wrong person's name or avatar.
	if len(suffixDB) > 1 {
		return nil
	}
	if len(suffixDB) == 1 {
		for _, apiCand := range suffixAPI {
			if apiCand.matchedNumber != suffixDB[0].matchedNumber {
				return nil
			}
		}
		copied := suffixDB[0].contact
		return &copied
	}
	if len(suffixAPI) == 1 {
		copied := suffixAPI[0].contact
		return &copied
	}
	return nil
}

func (bb *blueBubbles) SearchContactList(input string) ([]*imessage.Contact, error) {
	bb.log.Trace().Str("input", input).Msg("SearchContactList")

	query := strings.ToLower(strings.TrimSpace(input))
	if query == "" {
		return nil, nil
	}

	bb.contactsLock.RLock()
	defer bb.contactsLock.RUnlock()

	var matchedContacts []*imessage.Contact

	for i := range bb.contacts {
		contact := bb.contacts[i]
		contactFields := []string{
			strings.ToLower(contact.FirstName + " " + contact.LastName),
			strings.ToLower(contact.DisplayName),
			strings.ToLower(contact.Nickname),
		}

		for _, phoneNumber := range contact.PhoneNumbers {
			contactFields = append(contactFields, strings.ToLower(phoneNumber.Address))
		}

		for _, email := range contact.Emails {
			contactFields = append(contactFields, strings.ToLower(email.Address))
		}

		matches := fuzzy.Find(query, contactFields)

		if len(matches) > 0 {
			imessageContact := bb.convertBBContactToiMessageContact(&contact)
			matchedContacts = append(matchedContacts, imessageContact)
		}
	}

	return matchedContacts, nil
}

func (bb *blueBubbles) GetContactInfo(identifier string) (resp *imessage.Contact, err error) {
	bb.log.Trace().Str("identifier", identifier).Msg("GetContactInfo")

	contact := bb.matchHandleToContact(identifier)

	bb.log.Trace().Str("identifier", identifier).Bool("matched", contact != nil).Msg("GetContactInfo: lookup result")

	if contact != nil {
		resp = bb.convertBBContactToiMessageContact(contact)
		return resp, nil
	}
	err = errors.New("no contacts found for address")
	bb.log.Debug().Err(err).Str("identifier", identifier).Msg("No contacts matched address, aborting contact retrieval")
	return nil, err
}

func (bb *blueBubbles) GetContactList() (resp []*imessage.Contact, err error) {
	bb.log.Trace().Msg("GetContactList")

	bb.contactsLock.RLock()
	defer bb.contactsLock.RUnlock()

	resp = make([]*imessage.Contact, 0, len(bb.contacts))
	for i := range bb.contacts {
		contact := bb.contacts[i]
		imessageContact := bb.convertBBContactToiMessageContact(&contact)
		resp = append(resp, imessageContact)
	}

	return resp, nil
}

func (bb *blueBubbles) RefreshContactList() error {
	bb.log.Trace().Msg("refreshContactsList")

	bb.contactsRefreshLock.Lock()
	defer bb.contactsRefreshLock.Unlock()

	var contactResponse ContactResponse

	err := bb.apiGet("/api/v1/contact", map[string]string{
		"extraProperties": "avatar",
	}, &contactResponse)
	if err != nil {
		return err
	}

	bb.contactsLock.Lock()
	defer bb.contactsLock.Unlock()
	// Intentionally retain a non-empty cache when BlueBubbles returns zero
	// contacts. This guards against transient macOS Contacts permission outages
	// at the trade-off that a legitimately emptied contact list won't replace
	// the cache until restart. Callers log the returned error.
	if len(contactResponse.Data) == 0 && len(bb.contacts) > 0 {
		return fmt.Errorf("BlueBubbles returned empty contact list, retaining %d cached contacts", len(bb.contacts))
	}
	bb.contacts = contactResponse.Data
	bb.contactsLastRefresh = time.Now()

	return nil
}

func (bb *blueBubbles) convertBBContactToiMessageContact(bbContact *Contact) *imessage.Contact {
	var convertedID string
	var imageData []byte
	var err error

	switch id := bbContact.ID.(type) {
	case string:
		// id is already a string, use it as is
		convertedID = id
	case float64:
		// id is a float, convert it to a string
		convertedID = strconv.FormatFloat(id, 'f', -1, 64)
	case nil:
		convertedID = ""
	default:
		bb.log.Error().Interface("id", id).Msg("Unknown type for contact ID")
		convertedID = ""
	}

	if bbContact.Avatar != nil && *bbContact.Avatar != "" {
		imageData, err = base64.StdEncoding.DecodeString(*bbContact.Avatar)
		if err != nil {
			bb.log.Error().Err(err).Str("DisplayName", bbContact.DisplayName).Msg("Error decoding contact avatar")
		}
	}

	return &imessage.Contact{
		FirstName: bbContact.FirstName,
		LastName:  bbContact.LastName,
		Nickname:  bbContact.DisplayName,
		Phones:    convertPhones(bbContact.PhoneNumbers),
		Emails:    convertEmails(bbContact.Emails),
		UserGUID:  convertedID,
		Avatar:    imageData,
	}
}

func convertPhones(phoneNumbers []PhoneNumber) []string {
	var phones []string
	for _, phone := range phoneNumbers {
		// Convert the phone number format as needed
		phones = append(phones, phone.Address)
	}
	return phones
}

func convertEmails(emails []Email) []string {
	var emailAddresses []string
	for _, email := range emails {
		// Convert the email address format as needed
		emailAddresses = append(emailAddresses, email.Address)
	}
	return emailAddresses
}
